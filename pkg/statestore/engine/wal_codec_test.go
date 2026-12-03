package engine

import (
	"encoding/binary"
	"encoding/json"
	"errors"
	"runtime"
	"testing"

	"github.com/google/uuid"
	statev2 "github.com/inngest/inngest/pkg/execution/state/v2"
	"github.com/inngest/inngest/pkg/statestore"
	"github.com/oklog/ulid/v2"
)

// TestDecodeWALMigrateRunBoundsCounts sets each element count of a
// RecMigrateRun payload to 4 Mi.  the decoder must return ErrCorruptFrame
// without sizing an allocation from the count.
func TestDecodeWALMigrateRunBoundsCounts(t *testing.T) {
	s := statev2.MigrateState{
		Metadata: statev2.Metadata{
			ID: statev2.ID{
				RunID:      ulid.Make(),
				FunctionID: uuid.New(),
			},
			Config: *statev2.InitConfig(&statev2.Config{FunctionVersion: 1}),
		},
		Steps: map[string]json.RawMessage{
			"a": json.RawMessage(`1`),
		},
		Stack:        []string{"a"},
		PendingSteps: []string{"p"},
	}
	subs := []statestore.SubRecord{
		{
			Label: "fn",
			Key:   "d",
		},
	}
	metaAux, err := encodeMetaAux(&s.Metadata.Config, metaAuxKeys{})
	if err != nil {
		t.Fatalf("encodeMetaAux: %v", err)
	}
	payload, err := encodeWALMigrateRun(1, s, subs, statestore.MailboxWaitSet{}, nil, metaAux, nil, nil, 0, 1)
	if err != nil {
		t.Fatalf("encodeWALMigrateRun: %v", err)
	}
	if _, err := decodeWALMigrateRun(payload); err != nil {
		t.Fatalf("decode of a valid payload: %v", err)
	}

	// walk the payload to the offset of each count field.
	must := func(off int, err error) int {
		t.Helper()
		if err != nil {
			t.Fatalf("walk payload: %v", err)
		}
		return off
	}
	off := 1
	_, off, err = readUint64(payload, off)
	off = must(off, err)
	_, off, err = readStateID(payload, off)
	off = must(off, err)
	_, off, err = readUint16(payload, off)
	off = must(off, err)
	for i := 0; i < 8; i++ {
		_, off, err = readUint64(payload, off)
		off = must(off, err)
	}
	for i := 0; i < 3; i++ {
		_, off, err = readBytes32(payload, off)
		off = must(off, err)
	}
	counts := map[string]int{}
	counts["steps"] = off
	off += 4
	_, off, err = readStr16(payload, off)
	off = must(off, err)
	_, off, err = readBytes32(payload, off)
	off = must(off, err)
	counts["stack"] = off
	off += 4
	_, off, err = readStr16(payload, off)
	off = must(off, err)
	counts["pending"] = off
	off += 4
	_, off, err = readStr16(payload, off)
	off = must(off, err)
	counts["defers"] = off

	for name, at := range counts {
		if got := binary.LittleEndian.Uint32(payload[at:]); got != 1 {
			t.Fatalf("%s count at %d = %d, want 1", name, at, got)
		}
		stomped := append([]byte(nil), payload...)
		binary.LittleEndian.PutUint32(stomped[at:], 4<<20)
		var before, after runtime.MemStats
		runtime.ReadMemStats(&before)
		_, err := decodeWALMigrateRun(stomped)
		runtime.ReadMemStats(&after)
		if !errors.Is(err, ErrCorruptFrame) {
			t.Errorf("%s count stomped: err = %v, want ErrCorruptFrame", name, err)
		}
		if grew := after.TotalAlloc - before.TotalAlloc; grew > 1<<20 {
			t.Errorf("%s count stomped: decode of a %d byte payload allocated %d bytes", name, len(stomped), grew)
		}
	}
}
