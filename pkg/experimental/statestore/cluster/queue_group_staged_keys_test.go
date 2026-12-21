package cluster

import (
	"testing"

	"github.com/inngest/inngest/pkg/experimental/statestore/queue"
)

func TestQueueGroupStagedKeyRetirement(t *testing.T) {
	var p queueGroupPartition
	k1, k2 := queue.ItemKey{1}, queue.ItemKey{2}
	var ptr queue.PointerKey
	record := func(key queue.ItemKey, lsn uint64) {
		p.recordStagedItemKey(key, [16]byte{}, lsn, 1, false)
		p.recordStagedPointerLSN(ptr, lsn, false)
	}
	record(k1, 7)
	record(k1, 9)
	record(k2, 8)
	p.popStagedItemKeysThrough(8)
	if e, ok := p.lookupStagedItemKey(k1); !ok || e.lsn != 9 || !p.hasPendingStagedPointer(ptr, 8) {
		t.Fatal("retired a later record")
	}
	if _, ok := p.lookupStagedItemKey(k2); ok {
		t.Fatal("retained an applied key")
	}
	record(k2, 11)
	p.recordStagedItemKey(k1, [16]byte{1}, 12, 2, true)
	p.truncateStagedItemKeysAfter(9)
	if e, ok := p.lookupStagedItemKey(k1); !ok || e.lsn != 9 || e.resetGen != 1 || e.mustWaitApply || !p.hasPendingStagedPointer(ptr, 8) {
		t.Fatal("truncation lost an older staged record")
	}
	if _, ok := p.lookupStagedItemKey(k2); ok {
		t.Fatal("truncated key survived")
	}
	record(k2, 10)
	p.popStagedItemKeysThrough(9)
	if !p.hasPendingStagedPointer(ptr, 9) {
		t.Fatal("replacement lost its pointer")
	}
	p.clearStagedItemKeys()
	if p.hasPendingStagedPointer(ptr, 0) || len(p.stagedItemsByLSN)+len(p.stagedPtrsByLSN) != 0 {
		t.Fatal("staged keys survived reset")
	}
}

func TestQueueGroupStagedSequentialPointer(t *testing.T) {
	var p queueGroupPartition
	var ptr queue.PointerKey
	p.recordStagedPointerLSN(ptr, 5, false)
	p.recordStagedPointerLSN(ptr, 5, true)
	p.recordStagedPointerLSN(ptr, 6, false)
	p.recordStagedPointerLSN(ptr, 7, true)
	p.truncateStagedItemKeysAfter(6)
	if got := p.pendingPointer(ptr, 4); got.latest != 6 || got.sequential != 5 {
		t.Fatalf("lost staged mode change %+v", got)
	}
	p.popStagedItemKeysThrough(5)
	if got := p.pendingPointer(ptr, 5); got.latest != 6 || got.sequential > 5 {
		t.Fatalf("unexpected pending mode change %+v", got)
	}
	p.popStagedItemKeysThrough(6)
	if p.hasPendingStagedPointer(ptr, 0) {
		t.Fatal("retained pointer after last enqueue")
	}
	if p.stagedPtrsByLSN != nil || p.stagedPtrLSN != nil || p.maxStagedPtrLSN.Load() != 0 {
		t.Fatalf("expected nil pointer maps/slices on drain, got slice=%v map=%v max=%d",
			p.stagedPtrsByLSN != nil, p.stagedPtrLSN != nil, p.maxStagedPtrLSN.Load())
	}
}

func TestQueueGroupStagedKeysDrainAndCompaction(t *testing.T) {
	var p queueGroupPartition
	const total = 512
	const popThrough = 500

	for i := uint64(1); i <= total; i++ {
		var k queue.ItemKey
		k[0] = byte(i >> 8)
		k[1] = byte(i)
		ptr := queue.PointerKey{BucketID: i, KeyHash: i}
		p.recordStagedItemKey(k, [16]byte{}, i, 1, false)
		p.recordStagedPointerLSN(ptr, i, false)
	}
	if cap(p.stagedItemsByLSN) < total || cap(p.stagedPtrsByLSN) < total {
		t.Fatalf("expected initial capacity >= %d, got items=%d ptrs=%d",
			total, cap(p.stagedItemsByLSN), cap(p.stagedPtrsByLSN))
	}

	// Partial pop leaving 12 entries (len*4 <= cap, cap >= 256) must compact
	// backing arrays while preserving all remaining staged entries.
	p.popStagedItemKeysThrough(popThrough)
	const wantRem = total - popThrough
	if len(p.stagedItemsByLSN) != wantRem || len(p.stagedPtrsByLSN) != wantRem {
		t.Fatalf("expected %d remaining entries, got items=%d ptrs=%d",
			wantRem, len(p.stagedItemsByLSN), len(p.stagedPtrsByLSN))
	}
	if cap(p.stagedItemsByLSN) >= 256 || cap(p.stagedPtrsByLSN) >= 256 {
		t.Fatalf("expected compacted capacity < 256, got items=%d ptrs=%d",
			cap(p.stagedItemsByLSN), cap(p.stagedPtrsByLSN))
	}
	for i := uint64(popThrough + 1); i <= total; i++ {
		var k queue.ItemKey
		k[0] = byte(i >> 8)
		k[1] = byte(i)
		ptr := queue.PointerKey{BucketID: i, KeyHash: i}
		if e, ok := p.lookupStagedItemKey(k); !ok || e.lsn != i {
			t.Fatalf("missing surviving staged item key for lsn %d", i)
		}
		if !p.hasPendingStagedPointer(ptr, popThrough) {
			t.Fatalf("missing surviving staged pointer for lsn %d", i)
		}
	}

	// Draining through the final LSN must nil both slices and maps and reset maxStagedPtrLSN.
	p.popStagedItemKeysThrough(total)
	if p.stagedItemsByLSN != nil || p.stagedItemKeys != nil {
		t.Fatalf("expected nil item slice/map on drain, got slice=%v map=%v",
			p.stagedItemsByLSN != nil, p.stagedItemKeys != nil)
	}
	if p.stagedPtrsByLSN != nil || p.stagedPtrLSN != nil || p.maxStagedPtrLSN.Load() != 0 {
		t.Fatalf("expected nil ptr slice/map on drain, got slice=%v map=%v max=%d",
			p.stagedPtrsByLSN != nil, p.stagedPtrLSN != nil, p.maxStagedPtrLSN.Load())
	}

	// Truncating all entries must also nil both slices and maps and reset maxStagedPtrLSN.
	for i := uint64(1); i <= 16; i++ {
		var k queue.ItemKey
		k[0] = byte(i)
		ptr := queue.PointerKey{BucketID: i, KeyHash: i}
		p.recordStagedItemKey(k, [16]byte{}, i, 1, false)
		p.recordStagedPointerLSN(ptr, i, false)
	}
	p.truncateStagedItemKeysAfter(0)
	if p.stagedItemsByLSN != nil || p.stagedItemKeys != nil {
		t.Fatalf("expected nil item slice/map on full truncate, got slice=%v map=%v",
			p.stagedItemsByLSN != nil, p.stagedItemKeys != nil)
	}
	if p.stagedPtrsByLSN != nil || p.stagedPtrLSN != nil || p.maxStagedPtrLSN.Load() != 0 {
		t.Fatalf("expected nil ptr slice/map on full truncate, got slice=%v map=%v max=%d",
			p.stagedPtrsByLSN != nil, p.stagedPtrLSN != nil, p.maxStagedPtrLSN.Load())
	}
}
