package engine

import (
	"bytes"
	"encoding/hex"
	"reflect"
	"testing"

	"github.com/inngest/inngest/pkg/experimental/statestore/record"
	"github.com/oklog/ulid/v2"
)

func mustDecodeEngineHex(t *testing.T, s string) []byte {
	t.Helper()
	b, err := hex.DecodeString(s)
	if err != nil {
		t.Fatalf("hex.DecodeString: %v", err)
	}
	return b
}

func goldenEngineULID(seed byte) ulid.ULID {
	var id ulid.ULID
	for i := range id {
		id[i] = seed + byte(i)
	}
	return id
}

func goldenKey128(seed byte) record.Key128 {
	var k record.Key128
	for i := range k {
		k[i] = seed + byte(i)
	}
	return k
}

// Frozen on-disk WAL format fixtures for pkg/experimental/statestore/record/engine.
const (
	goldenWALCreateRunHex  = "01020068e5cf8b010000101112131415161718191a1b1c1d1e1f110003020000000000000080000000000000006468e5cf8b010000100000004400000001172b00000000c40bd58b0100000100505152535455565758595a5b5c5d5e5f0600616363742d3107006964656d2d6b310f0000007b22666e223a22637265617465227d1800000001000000100000007b226e616d65223a226576742f61227d1a000000010000000900737465702d696e2d31070000007b2278223a317d010000000600737465702d31070000007b2276223a317d04006d622d6104000000"
	goldenWALSaveStepHex   = "0202e86be5cf8b010000101112131415161718191a1b1c1d1e1f0600737465702d320c0000007b22726573223a226f6b227d400000000000000004006d622d62"
	goldenWALDeleteRunHex  = "0502d06fe5cf8b010000101112131415161718191a1b1c1d1e1f01040000000100505152535455565758595a5b5c5d5e5f00c40bd58b0100000600616363742d3107006964656d2d6b3100c40bd58b01000001000600616363742d310700707265762d6b30"
	goldenWALMigrateRunHex = "0802b873e5cf8b010000101112131415161718191a1b1c1d1e1f11000705000000000000001200000000000000200000000000000001000000000000000001000000000000f469e5cf8b0100001200000069000000011f4f00000000c40bd58b0100000100505152535455565758595a5b5c5d5e5f0600616363742d3107006964656d2d6b310100606162636465666768696a6b6c6d6e6f010600616363742d310700707265762d6b30100000007b22666e223a226d696772617465227d1a00000001000000120000007b226e616d65223a226576742f6d6967227d15000000010000000400696e2d61070000007b2269223a327d010000000600737465702d61070000007b226d223a317d04006d622d31010000000600737465702d6101000000060070656e642d31010000000500646566657205007375622d310101010000006d01000000704b000000010000000300772d3104006d622d310600737465702d610102000000776d0100000009006d622d636c6f7365640100310100000004006d622d320300772d300600737465702d610000000006000000"
)

func TestGoldenEngineWALCodecs(t *testing.T) {
	runID := goldenEngineULID(0x10)
	localKey := goldenKey128(0x50)
	globalKey := &record.GlobalKeyRef{Namespace: "acct-1", Key: "idem-k1"}

	t.Run("RecCreateRun", func(t *testing.T) {
		metaAux, err := encodeMetaAux([]byte(`{"fn":"create"}`), metaAuxKeys{
			LocalKeys:       []record.Key128{localKey},
			GlobalKey:       globalKey,
			IdemExpiresAtMS: 1_700_086_400_000,
		})
		if err != nil {
			t.Fatalf("encodeMetaAux: %v", err)
		}
		encEvents, err := encodeEvents([][]byte{[]byte(`{"name":"evt/a"}`)})
		if err != nil {
			t.Fatalf("encodeEvents: %v", err)
		}
		encStepInputs, err := encodeStepInputs(map[string][]byte{"step-in-1": []byte(`{"x":1}`)})
		if err != nil {
			t.Fatalf("encodeStepInputs: %v", err)
		}
		hdr := &hotRunHeader{
			Flags:        hdrFlagStartedAtSet | hdrFlagHasLiveIdem,
			UserFlags:    0x03,
			AuxVersion:   2,
			MetadataSize: 128,
			StartedAtMS:  1_700_000_000_100,
			EventSize:    16,
		}
		items := []record.KeyedBlob{
			{ID: "step-1", Data: []byte(`{"v":1}`), Tag: "mb-a"},
		}
		encoded, err := encodeWALCreateRun(1_700_000_000_000, runID, hdr, metaAux, encEvents, encStepInputs, items, 4)
		if err != nil {
			t.Fatalf("encodeWALCreateRun: %v", err)
		}

		frozen := mustDecodeEngineHex(t, goldenWALCreateRunHex)
		got, err := decodeWALCreateRun(frozen)
		if err != nil {
			t.Fatalf("decodeWALCreateRun(frozen): %v", err)
		}
		want := decodedWALCreateRun{
			NowMS:           1_700_000_000_000,
			Generation:      4,
			IdemExpiresAtMS: 1_700_086_400_000,
			Req: record.CreateRecordReq{
				ID: runID,
				Meta: record.RecordMeta{
					ID:           runID,
					Body:         []byte(`{"fn":"create"}`),
					MetaSize:     128,
					AuxVersion:   2,
					UserFlags:    0x03,
					StartedAtSet: true,
					StartedAtMS:  1_700_000_000_100,
				},
				Events:     [][]byte{[]byte(`{"name":"evt/a"}`)},
				EventSize:  16,
				Items:      items,
				ItemInputs: []record.KeyedBlob{{ID: "step-in-1", Data: []byte(`{"x":1}`)}},
				Keys: record.RecordKeys{
					LocalKeys: []record.Key128{localKey},
					GlobalKey: globalKey,
				},
			},
		}
		if !reflect.DeepEqual(got, want) {
			t.Fatalf("decodeWALCreateRun mismatch:\ngot:  %+v\nwant: %+v", got, want)
		}
		if !bytes.Equal(encoded, frozen) {
			t.Fatalf("encodeWALCreateRun drift:\ngot:  %x\nwant: %x", encoded, frozen)
		}
	})

	t.Run("RecSaveStep", func(t *testing.T) {
		encoded, err := encodeWALSaveStep(1_700_000_001_000, runID, "step-2", []byte(`{"res":"ok"}`), 64, "mb-b")
		if err != nil {
			t.Fatalf("encodeWALSaveStep: %v", err)
		}

		frozen := mustDecodeEngineHex(t, goldenWALSaveStepHex)
		got, err := decodeWALSaveStep(frozen)
		if err != nil {
			t.Fatalf("decodeWALSaveStep(frozen): %v", err)
		}
		want := decodedWALSaveStep{
			NowMS:             1_700_000_001_000,
			ID:                runID,
			StepID:            "step-2",
			Data:              []byte(`{"res":"ok"}`),
			MetadataSizeDelta: 64,
			ItemTag:           "mb-b",
		}
		if !reflect.DeepEqual(got, want) {
			t.Fatalf("decodeWALSaveStep mismatch:\ngot:  %+v\nwant: %+v", got, want)
		}
		if !bytes.Equal(encoded, frozen) {
			t.Fatalf("encodeWALSaveStep drift:\ngot:  %x\nwant: %x", encoded, frozen)
		}
	})

	t.Run("RecDeleteRun", func(t *testing.T) {
		tombs := []walDeleteTomb{
			{Key: localKey, ExpiresAtMS: 1_700_086_400_000},
		}
		prevGlobals := []record.GlobalKeyRef{
			{Namespace: "acct-1", Key: "prev-k0"},
		}
		encoded := encodeWALDeleteRun(
			1_700_000_002_000,
			runID,
			true,
			4,
			tombs,
			*globalKey,
			1_700_086_400_000,
			prevGlobals,
		)

		frozen := mustDecodeEngineHex(t, goldenWALDeleteRunHex)
		got, err := decodeWALDeleteRun(frozen)
		if err != nil {
			t.Fatalf("decodeWALDeleteRun(frozen): %v", err)
		}
		want := decodedWALDeleteRun{
			NowMS:           1_700_000_002_000,
			ID:              runID,
			Generation:      4,
			SkipOutbox:      true,
			Tombs:           tombs,
			GlobalKey:       *globalKey,
			IdemExpiresAtMS: 1_700_086_400_000,
			PrevGlobalKeys:  prevGlobals,
		}
		if !reflect.DeepEqual(got, want) {
			t.Fatalf("decodeWALDeleteRun mismatch:\ngot:  %+v\nwant: %+v", got, want)
		}
		if !bytes.Equal(encoded, frozen) {
			t.Fatalf("encodeWALDeleteRun drift:\ngot:  %x\nwant: %x", encoded, frozen)
		}
	})

	t.Run("RecMigrateRun", func(t *testing.T) {
		prevLocal := goldenKey128(0x60)
		prevGlobal := &record.GlobalKeyRef{Namespace: "acct-1", Key: "prev-k0"}
		req := record.CreateRecordReq{
			ID: runID,
			Meta: record.RecordMeta{
				ID:           runID,
				Body:         []byte(`{"fn":"migrate"}`),
				MetaSize:     256,
				AuxVersion:   5,
				UserFlags:    0x07,
				StartedAtSet: true,
				StartedAtMS:  1_700_000_000_500,
				EventSize:    18,
				StateSize:    32,
				StepCount:    1,
			},
			Events:     [][]byte{[]byte(`{"name":"evt/mig"}`)},
			EventSize:  18,
			Items:      []record.KeyedBlob{{ID: "step-a", Data: []byte(`{"m":1}`), Tag: "mb-1"}},
			ItemInputs: []record.KeyedBlob{{ID: "in-a", Data: []byte(`{"i":2}`)}},
			Order:      []string{"step-a"},
			Pending:    []string{"pend-1"},
			SubRecords: []record.SubRecord{
				{Key: "sub-1", Label: "defer", Status: 1, Meta: []byte("m"), Payload: []byte("p")},
			},
			MailboxWaits: record.MailboxWaitSet{
				Waits: []record.MailboxWait{
					{Mailbox: "mb-1", WaitID: "w-1", SeenItemID: "step-a", RequirePending: true, Meta: []byte("wm")},
				},
				Closed:   []string{"mb-closed"},
				Answered: []record.MailboxAnswer{{Mailbox: "mb-2", WaitID: "w-0", ItemID: "step-a"}},
			},
			Keys: record.RecordKeys{
				LocalKeys: []record.Key128{localKey},
				GlobalKey: globalKey,
			},
			ReplaceIfExists: true,
		}
		metaAux, err := encodeMetaAux(req.Meta.Body, metaAuxKeys{
			LocalKeys:       req.Keys.LocalKeys,
			GlobalKey:       req.Keys.GlobalKey,
			PrevKeys:        []prevKeyPair{{Local: prevLocal, Global: prevGlobal}},
			IdemExpiresAtMS: 1_700_086_400_000,
		})
		if err != nil {
			t.Fatalf("encodeMetaAux: %v", err)
		}
		encEvents, err := encodeEvents(req.Events)
		if err != nil {
			t.Fatalf("encodeEvents: %v", err)
		}
		encInputs, err := encodeStepInputs(map[string][]byte{"in-a": []byte(`{"i":2}`)})
		if err != nil {
			t.Fatalf("encodeStepInputs: %v", err)
		}
		encoded, err := encodeWALMigrateRun(1_700_000_003_000, req, metaAux, encEvents, encInputs, hdrFlagHasLiveIdem, 6)
		if err != nil {
			t.Fatalf("encodeWALMigrateRun: %v", err)
		}

		frozen := mustDecodeEngineHex(t, goldenWALMigrateRunHex)
		got, err := decodeWALMigrateRun(frozen)
		if err != nil {
			t.Fatalf("decodeWALMigrateRun(frozen): %v", err)
		}
		want := decodedWALMigrateRun{
			NowMS:      1_700_000_003_000,
			Generation: 6,
			Req:        req,
			Idem: migrateIdem{
				prevKeys:    []prevKeyPair{{Local: prevLocal, Global: prevGlobal}},
				hasLive:     true,
				expiresAtMS: 1_700_086_400_000,
			},
		}
		if !reflect.DeepEqual(got, want) {
			t.Fatalf("decodeWALMigrateRun mismatch:\ngot:  %+v\nwant: %+v", got, want)
		}
		if !bytes.Equal(encoded, frozen) {
			t.Fatalf("encodeWALMigrateRun drift:\ngot:  %x\nwant: %x", encoded, frozen)
		}
	})

	t.Run("RecCreateRun_QueueRoutingKey", func(t *testing.T) {
		var routeKey [16]byte
		for i := range routeKey {
			routeKey[i] = 0xa0 + byte(i)
		}
		metaAux, err := encodeMetaAux([]byte(`{"fn":"create-route"}`), metaAuxKeys{})
		if err != nil {
			t.Fatalf("encodeMetaAux: %v", err)
		}
		encEvents, err := encodeEvents(nil)
		if err != nil {
			t.Fatalf("encodeEvents: %v", err)
		}
		hdr := &hotRunHeader{
			Flags:           hdrFlagHasQueueRoute,
			UserFlags:       0x01,
			AuxVersion:      1,
			MetadataSize:    32,
			QueueRoutingKey: routeKey,
		}
		encoded, err := encodeWALCreateRun(1_700_000_004_000, runID, hdr, metaAux, encEvents, nil, nil, 1)
		if err != nil {
			t.Fatalf("encodeWALCreateRun: %v", err)
		}
		if err := validateRunWALPayloadFast(encoded); err != nil {
			t.Fatalf("validateRunWALPayloadFast: %v", err)
		}
		got, err := decodeWALCreateRun(encoded)
		if err != nil {
			t.Fatalf("decodeWALCreateRun: %v", err)
		}
		if got.Req.Meta.QueueRoutingKey != routeKey {
			t.Fatalf("QueueRoutingKey mismatch: got %x want %x", got.Req.Meta.QueueRoutingKey, routeKey)
		}
		// Truncated trailing QueueRoutingKey must return ErrCorruptFrame.
		truncated := encoded[:len(encoded)-1]
		if _, err := decodeWALCreateRun(truncated); err == nil {
			t.Fatalf("expected error decoding truncated QueueRoutingKey")
		}
		if err := validateRunWALPayloadFast(truncated); err == nil {
			t.Fatalf("expected validateRunWALPayloadFast error on truncated QueueRoutingKey")
		}
	})

	t.Run("RecMigrateRun_QueueRoutingKey", func(t *testing.T) {
		var routeKey [16]byte
		for i := range routeKey {
			routeKey[i] = 0xb0 + byte(i)
		}
		req := record.CreateRecordReq{
			ID: runID,
			Meta: record.RecordMeta{
				ID:              runID,
				Body:            []byte(`{"fn":"mig-route"}`),
				MetaSize:        64,
				QueueRoutingKey: routeKey,
			},
			Events:          [][]byte{},
			ReplaceIfExists: true,
		}
		metaAux, err := encodeMetaAux(req.Meta.Body, metaAuxKeys{})
		if err != nil {
			t.Fatalf("encodeMetaAux: %v", err)
		}
		encEvents, err := encodeEvents(req.Events)
		if err != nil {
			t.Fatalf("encodeEvents: %v", err)
		}
		encoded, err := encodeWALMigrateRun(1_700_000_005_000, req, metaAux, encEvents, nil, 0, 2)
		if err != nil {
			t.Fatalf("encodeWALMigrateRun: %v", err)
		}
		if err := validateRunWALPayloadFast(encoded); err != nil {
			t.Fatalf("validateRunWALPayloadFast: %v", err)
		}
		got, err := decodeWALMigrateRun(encoded)
		if err != nil {
			t.Fatalf("decodeWALMigrateRun: %v", err)
		}
		if got.Req.Meta.QueueRoutingKey != routeKey {
			t.Fatalf("QueueRoutingKey mismatch: got %x want %x", got.Req.Meta.QueueRoutingKey, routeKey)
		}
		truncated := encoded[:len(encoded)-4]
		if _, err := decodeWALMigrateRun(truncated); err == nil {
			t.Fatalf("expected error decoding truncated QueueRoutingKey in RecMigrateRun")
		}
		if err := validateRunWALPayloadFast(truncated); err == nil {
			t.Fatalf("expected validateRunWALPayloadFast error on truncated RecMigrateRun QueueRoutingKey")
		}
	})
}
