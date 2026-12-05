package cold

import (
	"bytes"
	"encoding/hex"
	"reflect"
	"testing"

	"github.com/oklog/ulid/v2"
)

func mustDecodeHex(t *testing.T, s string) []byte {
	t.Helper()
	b, err := hex.DecodeString(s)
	if err != nil {
		t.Fatalf("hex.DecodeString: %v", err)
	}
	return b
}

func goldenColdRunID(n byte) ulid.ULID {
	var id ulid.ULID
	for i := range id {
		id[i] = byte(i) + n
	}
	return id
}

func goldenColdSummary() Summary {
	var s Summary
	copy(s[:], "cold-golden-summary-v2")
	s[SummarySize-1] = 0x5a
	return s
}

// Frozen on-disk binary format fixtures for pkg/statestore/cold.
// Any intentional wire/disk format change requires explicit migration review.
const (
	goldenColdBlockHeaderHex = "49434c44020003002a000000080706050403020100f15365101112131415161718191a1b1c1d1e1f070000000100030000200000efbeadde07a70606"
	goldenColdNeedleFrameHex = "49524543630000000000000001000105202122232425262728292a2b2c2d2e2f03000000e8000000d69f3a44020001003930000000000000636f6c642d676f6c64656e2d73756d6d6172792d76320000000000000000000000000000000000000000000000000000000000000000005a020001000f0000006309f9554f00000008000000570000000a000000610000001000000071000000140000008500000030000000b500000033000000020000007b22666e223a22676f6c64656e227d64656665722d7632737465702d696e2d76325b7b226964223a226576742d31227d5d020000000600737465702d610600737465702d621ad73962696cb009001b000018000000c74b6748010002001009521486e337a3000000001b000000c74b6748000001000600737465702d610b0000007b226f6b223a747275657de45a95050600737465702d62080000007b226e223a34327dac87e96f"
	goldenColdTombstoneHex   = "4952454364000000000000000100040100000000000000000000000000000000000000004000000012e94bf6000000003a300000000000000000000000000000000000000000000000000000000000000000000000000000000000000000000000000000000000000000000000000000303132333435363738393a3b3c3d3e3f03000000000000000000000000000000404142434445464748494a4b4c4d4e4f09000000000000000000000000000000"
	goldenColdFooterTailHex  = "202122232425262728292a2b2c2d2e2f010001000105030000000000636f6c642d676f6c64656e2d73756d6d6172792d76320000000000000000000000000000000000000000000000000000000000000000005a303132333435363738393a3b3c3d3e3f0200010004010900000000000000000000000000000000000000000000000000000000000000000000000000000000000000000000000000000000000000000000000000494654520200010002000000000000000807060504030201331b412a7a7b272e3a30000000000000000000000000000000000000000000000000000000000000"
)

func TestGoldenColdBlockHeader(t *testing.T) {
	want := BlockHeader{
		Version:       FormatVersion,
		Flags:         FlagBlockSealed | FlagBlockJumbo,
		BlockID:       42,
		BlockEpoch:    0x0102030405060708,
		CreatedSec:    1_700_000_000,
		RunID:         goldenColdRunID(0x10),
		Generation:    7,
		StepSpanSeq:   1,
		StepSpanCount: 3,
		PayloadLen:    8192,
		PayloadCRC32C: 0xdeadbeef,
	}

	var encoded [PageSize]byte
	encodeBlockHeader(encoded[:], want)

	frozenPrefix := mustDecodeHex(t, goldenColdBlockHeaderHex)
	if len(frozenPrefix) != BlockHeaderSize {
		t.Fatalf("frozen block header len = %d, want %d", len(frozenPrefix), BlockHeaderSize)
	}
	var frozenPage [PageSize]byte
	copy(frozenPage[:], frozenPrefix)

	got, err := decodeBlockHeader(frozenPage[:])
	if err != nil {
		t.Fatalf("decodeBlockHeader(frozen): %v", err)
	}
	if !reflect.DeepEqual(got, want) {
		t.Fatalf("decodeBlockHeader mismatch:\ngot:  %+v\nwant: %+v", got, want)
	}
	if !bytes.Equal(encoded[:], frozenPage[:]) {
		t.Fatalf("encodeBlockHeader drift:\ngot:  %x\nwant: %x", encoded[:BlockHeaderSize], frozenPrefix)
	}
}

func TestGoldenColdNeedleRecord(t *testing.T) {
	runID := goldenColdRunID(0x20)
	summary := goldenColdSummary()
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
	hdr := RecordHeader{
		BlockEpoch: 99,
		RecordType: RecNormalRun,
		Flags:      0x05,
		RunID:      runID,
		Generation: 3,
		Reserved:   packBatchReserved(1, 2),
		WriteSeq:   12345,
		Summary:    summary,
	}

	payload, err := encodeNormalRunPayload(wantRun)
	if err != nil {
		t.Fatalf("encodeNormalRunPayload: %v", err)
	}
	encodedFrame := encodeRecordFrame(hdr, payload)
	nonZeroLen := RecordHeaderSize + len(payload)

	frozenPrefix := mustDecodeHex(t, goldenColdNeedleFrameHex)
	frozenFrame := make([]byte, PageSize)
	copy(frozenFrame, frozenPrefix)

	gotHdr, gotPayload, err := verifyRecordFrame(frozenFrame)
	if err != nil {
		t.Fatalf("verifyRecordFrame(frozen): %v", err)
	}
	if gotHdr.BlockEpoch != hdr.BlockEpoch ||
		gotHdr.PageCount != 1 ||
		gotHdr.RecordType != RecNormalRun ||
		gotHdr.Flags != hdr.Flags ||
		gotHdr.RunID != hdr.RunID ||
		gotHdr.Generation != hdr.Generation ||
		gotHdr.Reserved != hdr.Reserved ||
		gotHdr.WriteSeq != hdr.WriteSeq ||
		gotHdr.Summary != hdr.Summary {
		t.Fatalf("verifyRecordFrame header mismatch:\ngot:  %+v\nwant: %+v", gotHdr, hdr)
	}
	gotRun, err := decodeNormalRunPayload(gotHdr.RunID, gotHdr.Generation, gotPayload)
	if err != nil {
		t.Fatalf("decodeNormalRunPayload(frozen): %v", err)
	}
	if !reflect.DeepEqual(gotRun, wantRun) {
		t.Fatalf("decodeNormalRunPayload mismatch:\ngot:  %+v\nwant: %+v", gotRun, wantRun)
	}
	if !bytes.Equal(encodedFrame, frozenFrame) {
		t.Fatalf("encodeRecordFrame(RecNormalRun) drift:\ngot:  %x\nwant: %x", encodedFrame[:nonZeroLen], frozenPrefix)
	}
}

func TestGoldenColdTombstoneBatchRecord(t *testing.T) {
	wantEntries := []TombstoneEntry{
		{RunID: goldenColdRunID(0x30), Generation: 3},
		{RunID: goldenColdRunID(0x40), Generation: 9},
	}
	hdr := RecordHeader{
		BlockEpoch: 100,
		RecordType: RecTombstoneBatch,
		Flags:      0x01,
		WriteSeq:   12346,
	}

	payload := encodeTombstoneBatch(wantEntries)
	encodedFrame := encodeRecordFrame(hdr, payload)
	nonZeroLen := RecordHeaderSize + len(payload)

	frozenPrefix := mustDecodeHex(t, goldenColdTombstoneHex)
	frozenFrame := make([]byte, PageSize)
	copy(frozenFrame, frozenPrefix)

	gotHdr, gotPayload, err := verifyRecordFrame(frozenFrame)
	if err != nil {
		t.Fatalf("verifyRecordFrame(frozen tombstone): %v", err)
	}
	if gotHdr.BlockEpoch != hdr.BlockEpoch ||
		gotHdr.PageCount != 1 ||
		gotHdr.RecordType != RecTombstoneBatch ||
		gotHdr.Flags != hdr.Flags ||
		gotHdr.WriteSeq != hdr.WriteSeq {
		t.Fatalf("tombstone header mismatch:\ngot:  %+v\nwant: %+v", gotHdr, hdr)
	}
	gotEntries, err := decodeTombstoneBatch(gotPayload)
	if err != nil {
		t.Fatalf("decodeTombstoneBatch(frozen): %v", err)
	}
	if !reflect.DeepEqual(gotEntries, wantEntries) {
		t.Fatalf("decodeTombstoneBatch mismatch:\ngot:  %+v\nwant: %+v", gotEntries, wantEntries)
	}
	if !bytes.Equal(encodedFrame, frozenFrame) {
		t.Fatalf("encodeRecordFrame(RecTombstoneBatch) drift:\ngot:  %x\nwant: %x", encodedFrame[:nonZeroLen], frozenPrefix)
	}
}

func TestGoldenColdBlockFooter(t *testing.T) {
	const (
		blockEpoch  uint64 = 0x0102030405060708
		maxWriteSeq uint64 = 12346
	)
	wantEntries := []FooterEntry{
		{
			RunID:      goldenColdRunID(0x20),
			PageOff:    1,
			PageCnt:    1,
			RecordType: RecNormalRun,
			Flags:      0x05,
			Generation: 3,
			Reserved:   0,
			Summary:    goldenColdSummary(),
		},
		{
			RunID:      goldenColdRunID(0x30),
			PageOff:    2,
			PageCnt:    1,
			RecordType: RecTombstoneBatch,
			Flags:      0x01,
			Generation: 9,
			Reserved:   0,
		},
	}

	encodedBuf, footerPages := encodeFooterPages(wantEntries, blockEpoch, maxWriteSeq)
	if footerPages != 1 || len(encodedBuf) != PageSize {
		t.Fatalf("unexpected footer pages=%d len=%d", footerPages, len(encodedBuf))
	}
	tailLen := len(wantEntries)*FooterEntrySize + BlockTrailerSize
	tailOff := len(encodedBuf) - tailLen

	frozenTail := mustDecodeHex(t, goldenColdFooterTailHex)
	if len(frozenTail) != tailLen {
		t.Fatalf("frozen footer tail len = %d, want %d", len(frozenTail), tailLen)
	}
	frozenPage := make([]byte, PageSize)
	copy(frozenPage[tailOff:], frozenTail)

	gotTrailer, err := decodeBlockTrailer(frozenPage)
	if err != nil {
		t.Fatalf("decodeBlockTrailer(frozen): %v", err)
	}
	if gotTrailer.Version != FormatVersion ||
		gotTrailer.FooterPageCount != 1 ||
		gotTrailer.EntryCount != uint16(len(wantEntries)) ||
		gotTrailer.BlockEpoch != blockEpoch ||
		gotTrailer.MaxWriteSeq != maxWriteSeq {
		t.Fatalf("decodeBlockTrailer mismatch: %+v", gotTrailer)
	}
	gotEntries, err := decodeFooterEntries(frozenPage, gotTrailer)
	if err != nil {
		t.Fatalf("decodeFooterEntries(frozen): %v", err)
	}
	if !reflect.DeepEqual(gotEntries, wantEntries) {
		t.Fatalf("decodeFooterEntries mismatch:\ngot:  %+v\nwant: %+v", gotEntries, wantEntries)
	}
	if !bytes.Equal(encodedBuf, frozenPage) {
		t.Fatalf("encodeFooterPages drift:\ngot:  %x\nwant: %x", encodedBuf[tailOff:], frozenTail)
	}
}
