package queuev2

import (
	"context"
	"errors"
	"fmt"
	"slices"
	"testing"
	"time"

	"github.com/inngest/inngest/pkg/experimental/statestore/partition"
	"github.com/inngest/inngest/pkg/experimental/statestore/queue"
	"github.com/inngest/inngest/pkg/experimental/statestore/queue/coldstore"
	"github.com/inngest/inngest/pkg/experimental/statestore/sim"
)

type ackWriteProbe struct {
	coldstore.IndexBackend
	failure error
	calls   int
}

func (p *ackWriteProbe) Apply(fn func(coldstore.IndexWriter) error, lsn uint64) error {
	p.calls++
	return p.IndexBackend.Apply(func(w coldstore.IndexWriter) error {
		if err := fn(w); err != nil {
			return err
		}
		return p.failure
	}, lsn)
}

func TestIndexedColdAckRF3(t *testing.T) {
	ctx := context.Background()
	clk := sim.NewSimClock(time.Unix(1700000000, 0))
	var log []partition.MutationEnvelope
	primary := newTestReplica(t, 200, clk, 1, 1, RolePrimary, func(c *Config) {
		c.OnEnvelope = func(env partition.MutationEnvelope) error { log = append(log, env); return nil }
	})
	defer primary.close()
	f1 := newTestReplica(t, 201, clk, 1, 1, RoleFollower, nil)
	defer f1.close()
	f2 := newTestReplica(t, 202, clk, 1, 1, RoleFollower, nil)
	defer f2.close()
	ptr := makeTestPtr(1, 1, 1, 1, 1, 1)
	for i := range 33 {
		resp, err := primary.part.Enqueue(ctx, queue.EnqueueReq{Pointer: ptr, ItemID: fmt.Appendf(nil, "cold-%d", i), AtMS: clk.NowMS() + 120000, Payload: []byte("cold")})
		if err != nil || !resp.DirectCold {
			t.Fatalf("enqueue %d %+v %v", i, resp, err)
		}
	}
	for _, r := range []*testReplica{primary, f1, f2} {
		if r != primary {
			for _, env := range log {
				if err := r.part.ApplyEnvelope(ctx, env); err != nil {
					t.Fatal(err)
				}
			}
		}
		if err := r.cstore.FlushAndSeal(ctx); err != nil {
			t.Fatal(err)
		}
		if _, err := r.cstore.FlushPendingSST(ctx); err != nil {
			t.Fatal(err)
		}
	}
	clk.Advance(3 * time.Minute)
	cl, err := primary.part.ClaimBatch(ctx, ClaimBatchReq{Pointer: ptr, MaxItems: 32, LeaseTTLMS: 60000})
	if err != nil || len(cl.Items) != 32 {
		t.Fatalf("claim %d %v", len(cl.Items), err)
	}
	for _, r := range []*testReplica{f1, f2} {
		if err := r.part.ApplyEnvelope(ctx, log[len(log)-1]); err != nil {
			t.Fatal(err)
		}
	}
	for _, r := range []*testReplica{primary, f1, f2} {
		if _, err := r.part.Checkpoint(ctx); err != nil {
			t.Fatal(err)
		}
	}
	// change the local segment after the claim on one follower only.
	for _, m := range f1.cstore.ListSegmentManifests() {
		if _, err := f1.cstore.RelocateSegment(ctx, m.SegmentID); err != nil {
			t.Fatal(err)
		}
	}
	probe := &ackWriteProbe{IndexBackend: primary.idxSpy.inner}
	primary.idxSpy.inner = probe
	req := queue.AckLeaseBatchReq{}
	for _, it := range cl.Items {
		req.Items = append(req.Items, queue.AckLeaseReq{ItemIDHash: it.ItemKey, LeaseToken: it.Token.Token})
	}
	res, err := primary.part.AckLeaseBatch(ctx, req)
	if err != nil || len(res.Results) != 32 || probe.calls != 1 {
		t.Fatalf("ack writes=%d results=%d err=%v", probe.calls, len(res.Results), err)
	}
	for _, r := range res.Results {
		if r.Err != nil {
			t.Fatal(r.Err)
		}
	}
	ack := log[len(log)-1]
	ack.GroupLSN = 700
	fail := errors.New("fail before index commit")
	fp := &ackWriteProbe{IndexBackend: f1.idxSpy.inner, failure: fail}
	f1.idxSpy.inner = fp
	before := f1.part.AppliedSeq()
	if err := f1.part.ApplyEnvelope(ctx, ack); !errors.Is(err, fail) {
		t.Fatalf("failed apply %v", err)
	}
	if f1.part.AppliedSeq() != before || f1.part.inProg.Len() != 32 {
		t.Fatal("failed ACK consumed leases or advanced apply")
	}
	if got, err := f1.cstore.ScanDueEligibility(ctx, clk.NowMS(), 10); err != nil || len(got) != 1 || got[0].Count != 33 {
		t.Fatalf("failed ack eligibility %+v %v", got, err)
	}
	fp.failure = nil
	for _, r := range []*testReplica{f1, f2} {
		if err := r.part.ApplyEnvelope(ctx, ack); err != nil {
			t.Fatal(err)
		}
		if err := r.part.ApplyEnvelope(ctx, ack); err != nil {
			t.Fatal(err)
		}
		if got := r.cstore.WALReclaimFloor(); got != 700 {
			t.Fatalf("unflushed floor=%d", got)
		}
	}
	if fp.calls != 2 {
		t.Fatalf("failed attempt and replay wrote %d batches", fp.calls)
	}
	if err := f1.cstore.FlushIndex(ctx); err != nil {
		t.Fatal(err)
	}
	// one replica loses the ACK batch and the other keeps it.  both
	// restart from the same checkpoint with the old leases.
	for _, r := range []*testReplica{f1, f2} {
		crashAndReopenWithSpies(t, r, 1, 1, RoleFollower, nil)
		if err := r.part.ApplyEnvelope(ctx, ack); err != nil {
			t.Fatal(err)
		}
		r.part.SetRole(RolePrimary)
		if got, err := r.cstore.ScanDueEligibility(ctx, clk.NowMS(), 10); err != nil || len(got) != 1 || got[0].Count != 1 {
			t.Fatalf("replay eligibility %+v %v", got, err)
		}
		got, err := r.part.ClaimBatch(ctx, ClaimBatchReq{Pointer: ptr, MaxItems: 32, LeaseTTLMS: 60000})
		if err != nil || len(got.Items) != 1 || slices.ContainsFunc(cl.Items, func(it ClaimedItem) bool { return it.ItemKey == got.Items[0].ItemKey }) {
			t.Fatalf("after restart got %d items err=%v", len(got.Items), err)
		}
	}
}

func TestAdmitMatchesDecode(t *testing.T) {
	env, err := EncodeEnvelope(1, 1, 1, []WALOp{{Kind: OpEnqueueBatch, Items: []WALOp{{Kind: OpEnqueue, ItemID: []byte("id"), Payload: []byte("payload"), ClientID: "client"}}}})
	if err != nil {
		t.Fatal(err)
	}
	if err := ValidateEnvelopeOps(env); err != nil {
		t.Fatal(err)
	}
	if n := testing.AllocsPerRun(100, func() { _ = ValidateEnvelopeOps(env) }); n != 0 {
		t.Fatalf("admission allocated %.0f times", n)
	}
	check := func(env partition.MutationEnvelope) {
		t.Helper()
		_, err := DecodeEnvelopeOps(env)
		if got := ValidateEnvelopeOps(env); (got == nil) != (err == nil) {
			t.Fatalf("validation %v decode %v", got, err)
		}
	}
	raw := env.Payload
	for i := range raw {
		env.Payload = raw[:i:i]
		check(env)
		env.Payload = raw
		raw[i] ^= 0xff
		check(env)
		raw[i] ^= 0xff
	}
	env.BatchCount++
	check(env)
}

func TestSeenCheckpointOrder(t *testing.T) {
	var entries []seenRingEntry
	for i := range 10000 {
		k := queue.HashItemID(fmt.Appendf(nil, "seen-%d", i))
		if i%2 == 0 {
			clear(k[:12])
		}
		entries = append(entries, seenRingEntry{ItemKey: k, ExpSec: uint32(i)})
	}
	want := slices.Clone(entries)
	slices.SortFunc(want, func(a, b seenRingEntry) int {
		if a.ItemKey.Less(b.ItemKey) {
			return -1
		}
		if b.ItemKey.Less(a.ItemKey) {
			return 1
		}
		return 0
	})
	sortSeenEntries(entries, 0)
	if !slices.Equal(entries, want) {
		t.Fatal("checkpoint order changed")
	}
}

func TestStagedSequentialChildAfterLease(t *testing.T) {
	key := queue.ItemKey{12}
	env, err := EncodeEnvelope(1, 1, 1, []WALOp{{Kind: OpAckLease}, {Kind: OpCommitLease, Items: []WALOp{{Kind: OpEnqueue, ItemKey: key, Sequential: true}}}})
	if err != nil {
		t.Fatal(err)
	}
	n := 0
	ForEachStagedEnqueue(env, func(op *WALOp) {
		if op.ItemKey != key || !op.Sequential {
			t.Fatal("wrong staged child")
		}
		n++
	})
	if n != 1 {
		t.Fatalf("found %d staged enqueues", n)
	}
}
