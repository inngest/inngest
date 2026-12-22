package queuev2_test

import (
	"context"
	"fmt"
	"runtime"
	"testing"

	"github.com/inngest/inngest/pkg/experimental/statestore/queue"
)

// a run with one cold job shares a pointer with 5,000 cold jobs of other runs.
// the lookup must not copy the jobs of the other runs into memory.
func TestItemsByGroupMemoryIgnoresOtherRuns(t *testing.T) {
	ctx := context.Background()
	e := newColdBenchV2(t, 611)
	defer e.close()
	var ptr queue.PointerKey
	ptr.Scope.L1[0] = 1
	ptr.Scope.L4[0] = 10
	ptr.KeyHash = 100
	nowMS := e.clk.NowMS()
	enqueue := func(id string, group [16]byte, atMS int64) {
		t.Helper()
		if _, err := e.part.Enqueue(ctx, queue.EnqueueReq{
			Pointer: ptr,
			ItemID:  []byte(id),
			GroupID: group,
			AtMS:    atMS,
			Payload: []byte(id),
		}); err != nil {
			t.Fatal(err)
		}
	}
	for i := range 5_000 {
		enqueue(fmt.Sprintf("other-%d", i), coldBenchGroupID(nowMS, uint64(i+1)), nowMS+24*3600_000+int64(i))
	}
	target := coldBenchGroupID(nowMS, 9_000_000)
	enqueue("target", target, nowMS+3600_000)
	if err := e.cstore.FlushAndSync(ctx); err != nil {
		t.Fatal(err)
	}
	if _, err := e.cstore.FlushPendingSST(ctx); err != nil {
		t.Fatal(err)
	}

	const calls = 20
	var before, after runtime.MemStats
	runtime.ReadMemStats(&before)
	for range calls {
		resp, err := e.part.ItemsByGroup(ctx, target)
		if err != nil {
			t.Fatal(err)
		}
		if len(resp.Items) != 1 || resp.Items[0].ItemIDHash != queue.HashItemID([]byte("target")) {
			t.Fatalf("ItemsByGroup = %+v, want the one job of the run", resp.Items)
		}
	}
	runtime.ReadMemStats(&after)
	perCall := (after.TotalAlloc - before.TotalAlloc) / calls
	if perCall > 1<<20 {
		t.Fatalf("each call allocated %d bytes, want at most 1 MiB", perCall)
	}
	t.Logf("bytes per call=%d", perCall)
}
