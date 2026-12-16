package engine

import (
	"bytes"
	"testing"

	coldqueue "github.com/inngest/inngest/pkg/experimental/statestore/queue/engine/cold"
)

// TestCodec_OpRequeueWireFormat verifies that OpRequeue encodes and decodes
// cleanly with its 2-byte uint16 flags both with and without Attempt, and
// rejects unknown flag bits.
func TestCodec_OpRequeueWireFormat(t *testing.T) {
	ptr := makePtr(7, 8, 999)
	pl := []byte("requeue-payload")

	base := Mutation{
		Op:                      OpRequeue,
		ItemIDHash:              coldqueue.ItemKeyFromUint64(0x1122334455667788),
		LeaseToken:              42,
		AtMS:                    123456789,
		NowMS:                   123450000,
		HasPointer:              true,
		Pointer:                 ptr,
		HasFlags:                true,
		Flags:                   0xABCD,
		ReplacePayload:          true,
		Payload:                 pl,
		ExpectedExpiresAtMS:     123400000,
		HasExpectedLeaseVersion: true,
		ExpectedLeaseVersion:    3,
		IsScavenge:              true,
	}

	// 1. Without Attempt (HasAttempt=false).
	enc := AppendMutation(nil, &base)
	if enc[0] != byte(OpRequeue) {
		t.Fatalf("encoded opcode=%d, want OpRequeue (%d)", enc[0], OpRequeue)
	}
	if mutationWireLen(&base) != len(enc) {
		t.Fatalf("mutationWireLen=%d != encoded len=%d", mutationWireLen(&base), len(enc))
	}
	dec, err := DecodeMutations(nil, enc)
	if err != nil {
		t.Fatalf("DecodeMutations(OpRequeue): %v", err)
	}
	if len(dec) != 1 {
		t.Fatalf("got %d mutations, want 1", len(dec))
	}
	m := dec[0]
	if m.Op != OpRequeue || m.HasAttempt || m.Attempt != 0 {
		t.Fatalf("OpRequeue mismatch: Op=%d HasAttempt=%v Attempt=%d", m.Op, m.HasAttempt, m.Attempt)
	}
	if m.ItemIDHash != base.ItemIDHash || m.LeaseToken != base.LeaseToken || m.AtMS != base.AtMS || m.NowMS != base.NowMS {
		t.Fatalf("OpRequeue scalar mismatch: %+v", m)
	}
	if !m.HasPointer || m.Pointer != ptr || !m.HasFlags || m.Flags != base.Flags || !m.ReplacePayload || !bytes.Equal(m.Payload, pl) {
		t.Fatalf("OpRequeue optional fields mismatch: %+v", m)
	}
	if m.ExpectedExpiresAtMS != base.ExpectedExpiresAtMS || !m.HasExpectedLeaseVersion || m.ExpectedLeaseVersion != base.ExpectedLeaseVersion || !m.IsScavenge {
		t.Fatalf("OpRequeue scavenge fields mismatch: %+v", m)
	}

	// 2. With Attempt (HasAttempt=true).
	withAttempt := base
	withAttempt.HasAttempt = true
	withAttempt.Attempt = 9
	encAtt := AppendMutation(nil, &withAttempt)
	if encAtt[0] != byte(OpRequeue) {
		t.Fatalf("encoded opcode=%d, want OpRequeue (%d)", encAtt[0], OpRequeue)
	}
	if mutationWireLen(&withAttempt) != len(encAtt) {
		t.Fatalf("mutationWireLen(HasAttempt)=%d != encoded len=%d", mutationWireLen(&withAttempt), len(encAtt))
	}
	if len(encAtt) != len(enc)+4 {
		t.Fatalf("expected 4 extra bytes for Attempt, got %d vs %d", len(encAtt), len(enc))
	}
	decAtt, err := DecodeMutations(nil, encAtt)
	if err != nil {
		t.Fatalf("DecodeMutations(OpRequeue with Attempt): %v", err)
	}
	if len(decAtt) != 1 || decAtt[0].Op != OpRequeue || !decAtt[0].HasAttempt || decAtt[0].Attempt != 9 {
		t.Fatalf("decoded OpRequeue with Attempt mismatch: %+v", decAtt)
	}

	// 3. Unknown high flag bit must be rejected.
	bad := append([]byte(nil), enc...)
	bad[1+16+8+8+8+1] |= 0x80
	if _, err := DecodeMutations(nil, bad); err == nil {
		t.Fatal("DecodeMutations accepted unknown OpRequeue flag bit")
	}
}

// TestCodec_OpClaimLeanWireFormat verifies that OpClaim unconditionally omits
// ItemID, ConstraintKeys, and Payload from its WAL wire format while retaining
// the 46-byte fixed metadata tail and optional ExpectedMutLSN / LookaheadMS.
func TestCodec_OpClaimLeanWireFormat(t *testing.T) {
	ptr := makePtr(3, 5, 12345)
	bigPayload := bytes.Repeat([]byte("P"), 32<<10)
	bigCK := bytes.Repeat([]byte("K"), 512)
	cid := []byte("worker-client-42")
	gid := [16]byte{1, 2, 3, 4, 5, 6, 7, 8, 9, 10, 11, 12, 13, 14, 15, 16}
	owner := [16]byte{0xAA, 0xBB, 0xCC}

	full := Mutation{
		Op:                  OpClaim,
		Pointer:             ptr,
		ItemIDHash:          coldqueue.ItemKeyFromUint64(0xCAFEBABE),
		LeaseToken:          9999,
		LeaseExpiresAt:      1_700_000_030_000,
		OwnerID:             owner,
		NowMS:               1_700_000_000_000,
		Provisional:         true,
		Sequential:          true,
		ClientID:            cid,
		GroupID:             gid,
		AtMS:                1_699_999_999_000,
		EnqueueLSN:          77,
		Flags:               0x0013,
		Attempt:             4,
		ScavengeCount:       2,
		ProvisionalExpiries: 1,
		ExpectedMutLSN:      88,
		LookaheadMS:         5000,
		// Populated on input to prove the encoder unconditionally omits them.
		ItemID:         []byte("should-not-be-on-wire"),
		ConstraintKeys: bigCK,
		Payload:        bigPayload,
	}

	enc := AppendMutation(nil, &full)
	wantFixed := 1 + 84 + 16 + 8 + 8 + 16 + 8 + 1 + 1 + len(cid) + 46 + 8 + 8
	if len(enc) != wantFixed {
		t.Fatalf("lean OpClaim encoded len=%d, want %d (must not include 32 KiB payload)", len(enc), wantFixed)
	}
	if mutationWireLen(&full) != len(enc) {
		t.Fatalf("mutationWireLen=%d != encoded len=%d", mutationWireLen(&full), len(enc))
	}

	dec, err := DecodeMutations(nil, enc)
	if err != nil {
		t.Fatalf("DecodeMutations(lean OpClaim): %v", err)
	}
	if len(dec) != 1 {
		t.Fatalf("got %d mutations, want 1", len(dec))
	}
	m := dec[0]
	if m.Op != OpClaim || m.Pointer != ptr || m.ItemIDHash != full.ItemIDHash ||
		m.LeaseToken != full.LeaseToken || m.LeaseExpiresAt != full.LeaseExpiresAt ||
		m.OwnerID != owner || m.NowMS != full.NowMS ||
		!m.Provisional || !m.Sequential || !bytes.Equal(m.ClientID, cid) ||
		m.GroupID != gid || m.AtMS != full.AtMS || m.EnqueueLSN != full.EnqueueLSN ||
		m.Flags != full.Flags || m.Attempt != full.Attempt ||
		m.ScavengeCount != full.ScavengeCount || m.ProvisionalExpiries != full.ProvisionalExpiries ||
		m.ExpectedMutLSN != full.ExpectedMutLSN || m.LookaheadMS != full.LookaheadMS {
		t.Fatalf("decoded lean OpClaim field mismatch:\ngot =%+v\nwant=%+v", m, full)
	}
	if m.ItemID != nil || m.ConstraintKeys != nil || m.Payload != nil {
		t.Fatalf("decoded lean OpClaim must have nil ItemID/ConstraintKeys/Payload, got id=%d ck=%d pl=%d",
			len(m.ItemID), len(m.ConstraintKeys), len(m.Payload))
	}

	// Minimal OpClaim without ClientID, ExpectedMutLSN, or LookaheadMS: 189 B.
	minimal := full
	minimal.ClientID = nil
	minimal.ExpectedMutLSN = 0
	minimal.LookaheadMS = 0
	encMin := AppendMutation(nil, &minimal)
	if len(encMin) != 189 || mutationWireLen(&minimal) != 189 {
		t.Fatalf("minimal lean OpClaim len=%d wireLen=%d, want 189", len(encMin), mutationWireLen(&minimal))
	}
	decMin, err := DecodeMutations(nil, encMin)
	if err != nil || len(decMin) != 1 || decMin[0].ExpectedMutLSN != 0 || decMin[0].LookaheadMS != 0 || len(decMin[0].ClientID) != 0 {
		t.Fatalf("minimal lean OpClaim decode failed: dec=%+v err=%v", decMin, err)
	}

	// Truncation must fail cleanly.
	for cut := 1; cut < len(enc); cut++ {
		if _, err := DecodeMutations(nil, enc[:cut]); err == nil {
			t.Fatalf("DecodeMutations accepted truncated lean OpClaim of len %d/%d", cut, len(enc))
		}
	}

	// Zero LeaseToken must fail.
	badTok := append([]byte(nil), encMin...)
	for i := 1 + 84 + 16; i < 1+84+16+8; i++ {
		badTok[i] = 0
	}
	if _, err := DecodeMutations(nil, badTok); err == nil {
		t.Fatal("DecodeMutations accepted zero LeaseToken in OpClaim")
	}

	// Unknown flag bit must fail.
	badBits := append([]byte(nil), encMin...)
	badBits[1+84+16+8+8+16+8] |= 0x80
	if _, err := DecodeMutations(nil, badBits); err == nil {
		t.Fatal("DecodeMutations accepted unknown OpClaim flag bit")
	}
}
