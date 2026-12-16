package cluster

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

func attributionFromContext(ctx context.Context) Attribution {
	a, _ := ctx.Value(attributionKey{}).(Attribution)
	return a
}

func attributionID(id uuid.UUID) string {
	if id == uuid.Nil {
		return ""
	}
	return id.String()
}

const (
	attributionTag       = 1
	attributionSize      = 3 * 16
	attributionFieldSize = 1 + 4 + attributionSize
)

func (a Attribution) wireSize() int {
	if a == (Attribution{}) {
		return 0
	}
	return attributionFieldSize
}

// older nodes skip the field after the request body.  omit it if the
// extra bytes would cause the transport to reject the request.
func (w *binWriter) finishRecordRequest(a Attribution) []byte {
	if a != (Attribution{}) && len(w.buf) <= tcp.MaxBulkFrameBytes-attributionFieldSize {
		var ids [attributionSize]byte
		copy(ids[:16], a.AccountID[:])
		copy(ids[16:32], a.FunctionID[:])
		copy(ids[32:], a.AppID[:])
		w.putExtField(attributionTag, ids[:])
	}
	return w.buf
}

// read only after the decoder consumes the request body.  item data can
// end with the same bytes as the field.  incomplete IDs do not fail the RPC.
func (r *binReader) finishRecordRequest(h *ClientHeader) error {
	tail := r.b[r.off:]
	if len(tail) >= attributionFieldSize && tail[0] == attributionTag && binary.LittleEndian.Uint32(tail[1:5]) == attributionSize {
		copy(h.Attribution.AccountID[:], tail[5:21])
		copy(h.Attribution.FunctionID[:], tail[21:37])
		copy(h.Attribution.AppID[:], tail[37:53])
		r.off += attributionFieldSize
	}
	return r.checkDone()
}
