package engine

import (
	"encoding/binary"
	"errors"
	"runtime"
	"testing"

	"github.com/inngest/inngest/pkg/experimental/statestore/record"
	"github.com/oklog/ulid/v2"
)

// TestDecodeWALMigrateRunBoundsCounts sets each element count of a
// RecMigrateRun payload to 4 Mi. The decoder must return ErrCorruptFrame
// without sizing an allocation from the count.
func TestDecodeWALMigrateRunBoundsCounts(t *testing.T) {
	id := ulid.Make()
	req := record.CreateRecordReq{
		ID: id,
		Meta: record.RecordMeta{
			ID:   id,
			Body: []byte(`{"fv":1}`),
		},
		Items: []record.KeyedBlob{
			{ID: "a", Data: []byte(`1`)},
		},
		Order:   []string{"a"},
		Pending: []string{"p"},
		SubRecords: []record.SubRecord{
			{
				Label: "fn",
				Key:   "d",
			},
		},
		ReplaceIfExists: true,
	}
	metaAux, err := encodeMetaAux(req.Meta.Body, metaAuxKeys{})
	if err != nil {
		t.Fatalf("encodeMetaAux: %v", err)
	}
	payload, err := encodeWALMigrateRun(1, req, metaAux, nil, nil, 0, 1)
	if err != nil {
		t.Fatalf("encodeWALMigrateRun: %v", err)
	}
	if _, err := decodeWALMigrateRun(payload); err != nil {
		t.Fatalf("decode of a valid payload: %v", err)
	}

	// Walk the payload to the offset of each count field.
	must := func(off int, err error) int {
		t.Helper()
		if err != nil {
			t.Fatalf("walk payload: %v", err)
		}
		return off
	}
	off := 2
	_, off, err = readUint64(payload, off)
	off = must(off, err)
	_, off, err = readRunID(payload, off)
	off = must(off, err)
	_, off, err = readUint16(payload, off)
	off = must(off, err)
	off++ // UserFlags
	for i := 0; i < 6; i++ {
		_, off, err = readUint64(payload, off)
		off = must(off, err)
	}
	_, off, err = readUint32(payload, off) // req.EventSize
	off = must(off, err)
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
	_, off, err = readStr16(payload, off) // Tag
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

// TestDecodeWALDeleteRunBoundsPrevGlobalKeys verifies Code P2-3: stomping the
// trailing nPrev count in a RecDeleteRun payload to 65535 must return
// ErrCorruptFrame without allocating a slice sized from the untrusted count.
func TestDecodeWALDeleteRunBoundsPrevGlobalKeys(t *testing.T) {
	id := ulid.Make()
	payload := encodeWALDeleteRun(
		1000,
		id,
		false,
		1,
		nil,
		record.GlobalKeyRef{Namespace: "ns", Key: "gk"},
		2000,
		[]record.GlobalKeyRef{{Namespace: "pns", Key: "pk"}},
	)
	if _, err := decodeWALDeleteRun(payload); err != nil {
		t.Fatalf("decode of valid RecDeleteRun payload: %v", err)
	}

	// Walk to nPrev: header(2) + nowMS(8) + id(16) + flags(1) + gen(4) + nTombs(2)
	// + globalKey.Namespace(2+2) + globalKey.Key(2+2) + idemExpMS(8) = 49.
	nPrevOff := 2 + 8 + 16 + 1 + 4 + 2 + (2 + 2) + (2 + 2) + 8
	if got := binary.LittleEndian.Uint16(payload[nPrevOff:]); got != 1 {
		t.Fatalf("nPrev at %d = %d, want 1", nPrevOff, got)
	}
	stomped := append([]byte(nil), payload[:nPrevOff+2]...)
	binary.LittleEndian.PutUint16(stomped[nPrevOff:], 0xffff)

	var before, after runtime.MemStats
	runtime.ReadMemStats(&before)
	_, err := decodeWALDeleteRun(stomped)
	runtime.ReadMemStats(&after)
	if !errors.Is(err, ErrCorruptFrame) {
		t.Fatalf("stomped nPrev decode err = %v, want ErrCorruptFrame", err)
	}
	if grew := after.TotalAlloc - before.TotalAlloc; grew > 64<<10 {
		t.Fatalf("stomped nPrev decode of %d byte payload allocated %d bytes", len(stomped), grew)
	}
}
