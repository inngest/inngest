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
