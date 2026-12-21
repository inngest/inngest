package outbox

import (
	"context"
	"encoding/binary"
	"fmt"

	"github.com/inngest/inngest/pkg/experimental/statestore/partition"
)

// ReasonBadNoopPayload is the permanent rejection code returned by the
// OpKindNoop handler when intent.Payload does not decode as a NoopPayload.
const ReasonBadNoopPayload uint16 = 1

// NoopPayload is the domain payload carried by the reference OpKindNoop action.
type NoopPayload struct {
	Tag uint64
}

// EncodeNoopPayload encodes p as 8-byte little-endian matching OUTBOX.md.
func EncodeNoopPayload(p NoopPayload) []byte {
	var b [8]byte
	binary.LittleEndian.PutUint64(b[:], p.Tag)
	return b[:]
}

// DecodeNoopPayload strictly decodes an 8-byte NoopPayload.
func DecodeNoopPayload(b []byte) (NoopPayload, error) {
	if len(b) != 8 {
		return NoopPayload{}, fmt.Errorf("noop payload: want 8 bytes, got %d", len(b))
	}
	return NoopPayload{Tag: binary.LittleEndian.Uint64(b)}, nil
}

// StageNoopIntent stages a reference OpKindNoop intent inside the source
// partition's atomic batch using partSeq as SourceOpID.
func StageNoopIntent(
	r PartitionReader,
	w BatchWriter,
	srcPartID partition.PartitionID,
	partSeq partition.PartitionSeq,
	destPartID partition.PartitionID,
	tag uint64,
) error {
	return ApplyStageIntent(r, w, Intent{
		Key: OpKey{
			SourcePartID: srcPartID,
			SourceOpID:   partSeq,
		},
		DestPartID: destPartID,
		Kind:       OpKindNoop,
		Payload:    EncodeNoopPayload(NoopPayload{Tag: tag}),
	})
}

// RegisterNoopHandler registers the pure OpKindNoop destination handler on reg.
// Valid 8-byte payloads return Accepted echoing the encoded payload; malformed
// payloads return Rejected(ReasonBadNoopPayload) with no domain mutations.
func RegisterNoopHandler(reg *DestRegistry) error {
	return reg.Register(OpKindNoop, func(
		_ context.Context,
		_ PartitionReader,
		_ BatchWriter,
		_ partition.PartitionSeq,
		intent Intent,
	) (Outcome, error) {
		p, err := DecodeNoopPayload(intent.Payload)
		if err != nil {
			return Rejected(ReasonBadNoopPayload), nil
		}
		return Accepted(EncodeNoopPayload(p)), nil
	})
}
