package cold

import (
	"bytes"
	"reflect"
	"testing"

	"github.com/inngest/inngest/pkg/experimental/statestore/coldlog"
	"github.com/oklog/ulid/v2"
)

func goldenColdRunID(n byte) ulid.ULID {
	var id ulid.ULID
	for i := range id {
		id[i] = byte(i) + n
	}
	return id
}

func goldenColdSummary() Summary {
	var s Summary
	copy(s[:], "cold-sum-v2")
	s[SummarySize-1] = 0x5a
	return s
}

func TestColdLocBitLayoutRoundTrip(t *testing.T) {
	cases := []struct {
		name        string
		segID       uint64
		pageOff     uint16
		pageCnt     uint16
		isManifest  bool
		isOversized bool
		wantOff     uint16
		wantCnt     uint16
	}{
		{"normal_min", 1, 1, 1, false, false, 1, 1},
		{"normal_max", MaxSegID, MaxNormalPageOff, MaxNormalPageCnt, false, false, MaxNormalPageOff, MaxNormalPageCnt},
		{"manifest_packed", 123456789, 512, 16, true, false, 512, 16},
		{"oversized_manifest", (uint64(1) << 41) + 7, 99, 99, true, true, 1, 0},
		{"oversized_normal", 42, 7, 3, false, true, 1, 0},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			loc := EncodeColdLoc(tc.segID, tc.pageOff, tc.pageCnt, tc.isManifest, tc.isOversized)
			if loc.IsZero() {
				t.Fatal("EncodeColdLoc returned zero")
			}
			segID, off, cnt, isMan, isOver := DecodeColdLoc(loc)
			if segID != tc.segID || off != tc.wantOff || cnt != tc.wantCnt || isMan != tc.isManifest || isOver != tc.isOversized {
				t.Fatalf("DecodeColdLoc = (%d,%d,%d,%v,%v), want (%d,%d,%d,%v,%v)",
					segID, off, cnt, isMan, isOver, tc.segID, tc.wantOff, tc.wantCnt, tc.isManifest, tc.isOversized)
			}
			if loc.SegID() != tc.segID || loc.BlockID() != tc.segID || loc.PageOff() != tc.wantOff ||
				loc.PageCnt() != tc.wantCnt || loc.IsManifest() != tc.isManifest || loc.IsOversized() != tc.isOversized {
				t.Fatalf("accessor mismatch for loc %#x", uint64(loc))
			}
		})
	}
	if EncodeColdLoc(0, 1, 1, false, false) != 0 {
		t.Fatal("segID=0 must encode to zero ColdLoc")
	}
	if EncodeColdLoc(MaxSegID+1, 1, 1, false, false) != 0 {
		t.Fatal("segID > MaxSegID must encode to zero ColdLoc")
	}
}

func TestRunRecordMetaAndUserFooterRoundTrip(t *testing.T) {
	runID := goldenColdRunID(0x20)
	sum := goldenColdSummary()
	meta := encodeRunRecordMeta(runID, 7, sum)
	if len(meta) != RunRecordMetaSize {
		t.Fatalf("meta len = %d, want %d", len(meta), RunRecordMetaSize)
	}
	gotID, gotGen, gotSum, err := decodeRunRecordMeta(meta[:])
	if err != nil {
		t.Fatalf("decodeRunRecordMeta: %v", err)
	}
	if gotID != runID || gotGen != 7 || gotSum != sum {
		t.Fatalf("decodeRunRecordMeta = (%v,%d,%x), want (%v,7,%x)", gotID, gotGen, gotSum, runID, sum)
	}

	tombEntries := []TombstoneEntry{
		{RunID: goldenColdRunID(0x30), Generation: 3, WALlsn: 100},
		{RunID: goldenColdRunID(0x40), Generation: 9, WALlsn: 250},
	}
	tMeta, maxLSN := encodeTombBatchMeta(tombEntries)
	if maxLSN != 250 {
		t.Fatalf("maxLSN = %d, want 250", maxLSN)
	}
	cnt, minG, maxG, gotLSN, firstID, err := decodeTombBatchMeta(tMeta[:])
	if err != nil {
		t.Fatalf("decodeTombBatchMeta: %v", err)
	}
	if cnt != 2 || minG != 3 || maxG != 9 || gotLSN != 250 || firstID != tombEntries[0].RunID {
		t.Fatalf("decodeTombBatchMeta mismatch: cnt=%d min=%d max=%d lsn=%d first=%v", cnt, minG, maxG, gotLSN, firstID)
	}

	ufRaw, err := buildRunUserFooter(coldlog.SealMeta{
		SegmentID:   5,
		PartitionID: 12,
		StreamKind:  StreamKindRunData,
		Flags:       coldlog.SegFlagOversizedSingle,
		RecordCount: 2,
		MaxWALSeq:   400,
		Entries: []coldlog.RecordMetaEntry{
			{
				Ref:    coldlog.PayloadRef{SegmentID: 5, Offset: PageSize, Length: 1200},
				WALSeq: 300,
				Flags:  packRecordFlags(RecNormalRun, 0),
				Meta:   meta[:],
			},
			{
				Ref:    coldlog.PayloadRef{SegmentID: 5, Offset: 2 * PageSize, Length: 5000},
				WALSeq: 400,
				Flags:  packRecordFlags(RecManifest, 0),
				Meta:   meta[:],
			},
		},
	})
	if err != nil {
		t.Fatalf("buildRunUserFooter: %v", err)
	}
	if len(ufRaw) != RunUserFooterSize {
		t.Fatalf("RunUserFooter len = %d, want %d", len(ufRaw), RunUserFooterSize)
	}
	uf, err := DecodeRunUserFooter(ufRaw)
	if err != nil {
		t.Fatalf("DecodeRunUserFooter: %v", err)
	}
	if uf.StreamKind != StreamKindRunData || uf.NormalRunCount != 1 || uf.ManifestCount != 1 ||
		uf.Flags&(RunFooterFlagOversized|RunFooterFlagNonZeroSummary) != (RunFooterFlagOversized|RunFooterFlagNonZeroSummary) ||
		uf.LiveRecordBytes != 3*PageSize || uf.MaxFlushedLSN != 400 || uf.MinRunID != runID || uf.MaxRunID != runID {
		t.Fatalf("unexpected RunUserFooter: %+v", uf)
	}

	// Single bitflip in UserFooter must fail CRC verification.
	corrupt := bytes.Clone(ufRaw)
	corrupt[10] ^= 0x01
	if _, err := DecodeRunUserFooter(corrupt); err == nil {
		t.Fatal("expected corrupt RunUserFooter to fail DecodeRunUserFooter")
	}
}

func TestSegmentEntryAndNormalRunPayloadRoundTrip(t *testing.T) {
	se := SegmentEntry{
		SegID:         (uint64(1) << 35) + 99,
		Offset:        8 * PageSize,
		Length:        123456,
		PayloadCRC32C: 0xdeadbeef,
		Flags:         SegFlagDelta,
	}
	var raw [SegmentEntrySize]byte
	encodeSegmentEntry(raw[:], se)
	gotSE, err := decodeSegmentEntry(raw[:])
	if err != nil {
		t.Fatalf("decodeSegmentEntry: %v", err)
	}
	if gotSE != se {
		t.Fatalf("decodeSegmentEntry = %+v, want %+v", gotSE, se)
	}

	runID := goldenColdRunID(0x20)
	wantRun := &ColdRunData{
		RunID:       runID,
		Generation:  3,
		MetaBytes:   []byte(`{"fn":"golden"}`),
		DeferBytes:  []byte("defer-v2"),
		StepInBytes: []byte("step-in-v2"),
		EventsBytes: []byte(`[{"id":"evt-1"}]`),
		StackIDs:    []string{"step-a", "step-b"},
		Steps: []ColdStep{
			{ID: "step-a", Data: []byte(`{"ok":true}`), StackIndex: 0, Flags: 1},
			{ID: "step-b", Data: []byte(`{"n":42}`), StackIndex: 1, Flags: 2},
		},
	}
	payload, err := encodeNormalRunPayload(wantRun)
	if err != nil {
		t.Fatalf("encodeNormalRunPayload: %v", err)
	}
	gotRun, err := decodeNormalRunPayload(runID, 3, payload)
	if err != nil {
		t.Fatalf("decodeNormalRunPayload: %v", err)
	}
	if !reflect.DeepEqual(gotRun, wantRun) {
		t.Fatalf("decodeNormalRunPayload mismatch:\ngot:  %+v\nwant: %+v", gotRun, wantRun)
	}

	wantTombs := []TombstoneEntry{
		{RunID: goldenColdRunID(0x30), Generation: 3},
		{RunID: goldenColdRunID(0x40), Generation: 9},
	}
	tRaw := encodeTombstoneBatch(wantTombs)
	gotTombs, err := decodeTombstoneBatch(tRaw)
	if err != nil {
		t.Fatalf("decodeTombstoneBatch: %v", err)
	}
	if !reflect.DeepEqual(gotTombs, wantTombs) {
		t.Fatalf("decodeTombstoneBatch mismatch:\ngot:  %+v\nwant: %+v", gotTombs, wantTombs)
	}
}
