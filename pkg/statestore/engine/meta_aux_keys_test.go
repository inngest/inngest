package engine

import (
	"bytes"
	"context"
	"encoding/binary"
	"strings"
	"testing"
	"time"

	"github.com/inngest/inngest/pkg/statestore"
	"github.com/inngest/inngest/pkg/statestore/sim"
	"github.com/oklog/ulid/v2"
)

func makeTestKey128(tag byte) statestore.Key128 {
	var k statestore.Key128
	for i := range k {
		k[i] = tag + byte(i)
	}
	return k
}

func makeMetaAuxTestULID(tsMS uint64, tag byte) ulid.ULID {
	var id ulid.ULID
	_ = id.SetTime(tsMS)
	for i := 6; i < 16; i++ {
		id[i] = tag + byte(i)
	}
	return id
}

func TestExtractIdemInfoKeysFirstChunk0FastPath(t *testing.T) {
	ctx := context.Background()
	clk := sim.NewSimClock(time.UnixMilli(1_760_000_000_000).UTC())
	eng, err := New(
		WithClock(clk),
		WithArenaBytes(16<<20),
		WithMaxOverflowBytes(16<<20),
		WithMaxRuns(128),
		WithAuxMaxEntries(512),
		WithKeyTTL(24*time.Hour),
		WithClaimTTL(24*time.Hour),
	)
	if err != nil {
		t.Fatalf("New: %v", err)
	}
	defer func() { _ = eng.Close() }()

	t.Run("inline MetaAux", func(t *testing.T) {
		id := makeMetaAuxTestULID(1_760_000_000_000, 1)
		k1 := makeTestKey128(0x10)
		k2 := makeTestKey128(0x20)
		gk := statestore.GlobalKeyRef{Namespace: "acct-1", Key: "inline-key"}
		body := []byte(`{"inline":true}`)

		_, err := eng.CreateRecord(ctx, statestore.CreateRecordReq{
			ID:     id,
			Meta:   statestore.RecordMeta{ID: id, Body: body},
			Events: [][]byte{[]byte(`{"e":1}`)},
			Keys: statestore.RecordKeys{
				LocalKeys: []statestore.Key128{k1, k2},
				GlobalKey: &gk,
			},
		})
		if err != nil {
			t.Fatalf("CreateRecord inline: %v", err)
		}

		hint := uint32(eng.index.SprigFor(id))
		sp, bi, ok := eng.index.tryRLockSprig(id)
		if !ok {
			t.Fatal("engine closed")
		}
		_, ent, found := sp.findLocked(bi, id)
		if !found {
			sp.mu.RUnlock()
			t.Fatal("record not found")
		}
		headChunk, err := eng.alloc.SliceHint(SlabHandle(ent.HotHandle), hint)
		if err != nil {
			sp.mu.RUnlock()
			t.Fatalf("SliceHint head: %v", err)
		}
		hdr, err := decodeHotRunHeader(headChunk)
		if err != nil {
			sp.mu.RUnlock()
			t.Fatalf("decodeHotRunHeader: %v", err)
		}
		if hdr.MetaAuxHandle != InvalidHandle || hdr.InlineMetaAuxLen == 0 {
			sp.mu.RUnlock()
			t.Fatalf("expected inline MetaAux, got handle=%v inlineLen=%d", hdr.MetaAuxHandle, hdr.InlineMetaAuxLen)
		}
		info, err := eng.extractIdemInfoLocked(SlabHandle(ent.HotHandle), hint)
		sp.mu.RUnlock()
		if err != nil {
			t.Fatalf("extractIdemInfoLocked: %v", err)
		}
		if !key128SlicesEqual(info.localKeys, []statestore.Key128{k1, k2}) {
			t.Fatalf("localKeys mismatch: got %v", info.localKeys)
		}
		if info.globalKey == nil || *info.globalKey != gk {
			t.Fatalf("globalKey mismatch: got %+v want %+v", info.globalKey, gk)
		}
		if info.idemExpiresAtMS <= 0 {
			t.Fatalf("expected positive idemExpiresAtMS, got %d", info.idemExpiresAtMS)
		}
	})

	t.Run("overflow 64KiB Body and multi-chunk chain skip trailing chunks", func(t *testing.T) {
		// 1. 64 KiB Body overflows MetaAux off the head chunk.
		id64 := makeMetaAuxTestULID(1_760_000_000_001, 2)
		k64 := makeTestKey128(0x31)
		gk64 := statestore.GlobalKeyRef{Namespace: "acct-2", Key: "overflow-64k-key"}
		body64 := bytes.Repeat([]byte("A"), 64<<10)
		if _, err := eng.CreateRecord(ctx, statestore.CreateRecordReq{
			ID:     id64,
			Meta:   statestore.RecordMeta{ID: id64, Body: body64},
			Events: [][]byte{[]byte(`{"e":2}`)},
			Keys:   statestore.RecordKeys{LocalKeys: []statestore.Key128{k64}, GlobalKey: &gk64},
		}); err != nil {
			t.Fatalf("CreateRecord 64KiB overflow: %v", err)
		}
		hint64 := uint32(eng.index.SprigFor(id64))
		sp64, bi64, ok := eng.index.tryRLockSprig(id64)
		if !ok {
			t.Fatal("engine closed")
		}
		_, ent64, found := sp64.findLocked(bi64, id64)
		if !found {
			sp64.mu.RUnlock()
			t.Fatal("64KiB record not found")
		}
		head64, err := eng.alloc.SliceHint(SlabHandle(ent64.HotHandle), hint64)
		if err != nil {
			sp64.mu.RUnlock()
			t.Fatalf("SliceHint head64: %v", err)
		}
		hdr64, err := decodeHotRunHeader(head64)
		if err != nil {
			sp64.mu.RUnlock()
			t.Fatalf("decodeHotRunHeader 64KiB: %v", err)
		}
		if hdr64.MetaAuxHandle == InvalidHandle {
			sp64.mu.RUnlock()
			t.Fatal("expected overflow MetaAuxHandle for 64 KiB Body")
		}
		info64, err := eng.extractIdemInfoLocked(SlabHandle(ent64.HotHandle), hint64)
		sp64.mu.RUnlock()
		if err != nil {
			t.Fatalf("extractIdemInfoLocked 64KiB: %v", err)
		}
		if !key128SlicesEqual(info64.localKeys, []statestore.Key128{k64}) || info64.globalKey == nil || *info64.globalKey != gk64 {
			t.Fatalf("64KiB idem info mismatch: %+v", info64)
		}

		// 2. >4 MiB Body forces a multi-chunk MetaAux slab chain (chunk0 -> chunk1).
		id := makeMetaAuxTestULID(1_760_000_000_002, 4)
		k1 := makeTestKey128(0x30)
		k2 := makeTestKey128(0x40)
		gk := statestore.GlobalKeyRef{Namespace: "acct-2", Key: "overflow-body-key"}
		bigBody := bytes.Repeat([]byte("B"), SlabSize+(8<<10))

		_, err = eng.CreateRecord(ctx, statestore.CreateRecordReq{
			ID:     id,
			Meta:   statestore.RecordMeta{ID: id, Body: bigBody},
			Events: [][]byte{[]byte(`{"e":2}`)},
			Keys: statestore.RecordKeys{
				LocalKeys: []statestore.Key128{k1, k2},
				GlobalKey: &gk,
			},
		})
		if err != nil {
			t.Fatalf("CreateRecord multi-chunk overflow: %v", err)
		}

		hint := uint32(eng.index.SprigFor(id))
		sp, bi, ok := eng.index.tryRLockSprig(id)
		if !ok {
			t.Fatal("engine closed")
		}
		_, ent, found := sp.findLocked(bi, id)
		if !found {
			sp.mu.RUnlock()
			t.Fatal("record not found")
		}
		headChunk, err := eng.alloc.SliceHint(SlabHandle(ent.HotHandle), hint)
		if err != nil {
			sp.mu.RUnlock()
			t.Fatalf("SliceHint head: %v", err)
		}
		hdr, err := decodeHotRunHeader(headChunk)
		if err != nil {
			sp.mu.RUnlock()
			t.Fatalf("decodeHotRunHeader: %v", err)
		}
		if hdr.MetaAuxHandle == InvalidHandle {
			sp.mu.RUnlock()
			t.Fatal("expected overflow MetaAuxHandle for >4 MiB Body")
		}
		chunk0, err := eng.alloc.SliceHint(hdr.MetaAuxHandle, hint)
		if err != nil {
			sp.mu.RUnlock()
			t.Fatalf("SliceHint chunk0: %v", err)
		}
		nextHandle := SlabHandle(binary.LittleEndian.Uint64(chunk0[0:8]))
		if nextHandle == InvalidHandle {
			sp.mu.RUnlock()
			t.Fatal("expected multi-chunk MetaAux chain (chunk0.next != InvalidHandle)")
		}
		chunk1, err := eng.alloc.SliceHint(nextHandle, hint)
		if err != nil {
			sp.mu.RUnlock()
			t.Fatalf("SliceHint chunk1: %v", err)
		}

		// Poison chunk1's used-bytes header so any full-chain traversal returns
		// ErrCorruptFrame. Because MetaAux encodes keys FIRST, extractIdemInfoLocked
		// must succeed purely from chunk0 without reading chunk1.
		savedChunk1Used := binary.LittleEndian.Uint32(chunk1[8:12])
		binary.LittleEndian.PutUint32(chunk1[8:12], 0xFFFFFFFF)

		info, extractErr := eng.extractIdemInfoLocked(SlabHandle(ent.HotHandle), hint)
		sp.mu.RUnlock()

		if extractErr != nil {
			binary.LittleEndian.PutUint32(chunk1[8:12], savedChunk1Used)
			t.Fatalf("extractIdemInfoLocked should not read chunk1, got err: %v", extractErr)
		}
		if !key128SlicesEqual(info.localKeys, []statestore.Key128{k1, k2}) {
			binary.LittleEndian.PutUint32(chunk1[8:12], savedChunk1Used)
			t.Fatalf("localKeys mismatch: got %v", info.localKeys)
		}
		if info.globalKey == nil || *info.globalKey != gk {
			binary.LittleEndian.PutUint32(chunk1[8:12], savedChunk1Used)
			t.Fatalf("globalKey mismatch: got %+v want %+v", info.globalKey, gk)
		}

		// Confirm a full SectionMeta read DOES traverse chunk1 and observes the
		// poisoned header.
		if _, loadErr := eng.LoadSections(ctx, id, statestore.SectionMeta); loadErr == nil {
			binary.LittleEndian.PutUint32(chunk1[8:12], savedChunk1Used)
			t.Fatal("expected LoadSections(SectionMeta) to fail on poisoned chunk1")
		}

		// Restore chunk1 and confirm LoadSections(SectionMeta) succeeds cleanly.
		binary.LittleEndian.PutUint32(chunk1[8:12], savedChunk1Used)
		sec, err := eng.LoadSections(ctx, id, statestore.SectionMeta)
		if err != nil {
			t.Fatalf("LoadSections after restore: %v", err)
		}
		if !bytes.Equal(sec.Meta.Body, bigBody) {
			t.Fatalf("restored Body mismatch: got %d bytes want %d", len(sec.Meta.Body), len(bigBody))
		}
	})

	t.Run("multi-chunk key section falls back to readBlobChain", func(t *testing.T) {
		id := makeMetaAuxTestULID(1_760_000_000_003, 3)
		k1 := makeTestKey128(0x50)
		gk := statestore.GlobalKeyRef{Namespace: "acct-3", Key: strings.Repeat("K", 6000)}
		body := []byte(`{"largeKey":true}`)

		_, err := eng.CreateRecord(ctx, statestore.CreateRecordReq{
			ID:     id,
			Meta:   statestore.RecordMeta{ID: id, Body: body},
			Events: [][]byte{[]byte(`{"e":3}`)},
			Keys: statestore.RecordKeys{
				LocalKeys: []statestore.Key128{k1},
				GlobalKey: &gk,
			},
		})
		if err != nil {
			t.Fatalf("CreateRecord large key: %v", err)
		}

		hint := uint32(eng.index.SprigFor(id))
		sp, bi, ok := eng.index.tryRLockSprig(id)
		if !ok {
			t.Fatal("engine closed")
		}
		_, ent, found := sp.findLocked(bi, id)
		if !found {
			sp.mu.RUnlock()
			t.Fatal("record not found")
		}
		headChunk, err := eng.alloc.SliceHint(SlabHandle(ent.HotHandle), hint)
		if err != nil {
			sp.mu.RUnlock()
			t.Fatalf("SliceHint head: %v", err)
		}
		hdr, err := decodeHotRunHeader(headChunk)
		if err != nil {
			sp.mu.RUnlock()
			t.Fatalf("decodeHotRunHeader: %v", err)
		}
		// Repack the existing MetaAux bytes across two small chunks so chunk0
		// holds only part of the key section, forcing extractIdemInfoLocked to
		// fall back to readBlobChain.
		origAux, err := readBlobChain(eng.alloc, hdr.MetaAuxHandle, hint)
		if err != nil {
			sp.mu.RUnlock()
			t.Fatalf("readBlobChain: %v", err)
		}
		splitAt := 64 // strictly smaller than metaAuxHeaderSize + keySectionLen
		h0, c0, err := eng.alloc.AllocHint(chunkHeaderSize+splitAt, hint)
		if err != nil {
			sp.mu.RUnlock()
			t.Fatalf("AllocHint c0: %v", err)
		}
		h1, c1, err := eng.alloc.AllocHint(chunkHeaderSize+len(origAux)-splitAt, hint)
		if err != nil {
			sp.mu.RUnlock()
			t.Fatalf("AllocHint c1: %v", err)
		}
		binary.LittleEndian.PutUint64(c0[0:8], uint64(h1))
		binary.LittleEndian.PutUint32(c0[8:12], uint32(splitAt))
		binary.LittleEndian.PutUint32(c0[12:16], uint32(len(origAux)))
		copy(c0[chunkHeaderSize:], origAux[:splitAt])

		binary.LittleEndian.PutUint64(c1[0:8], uint64(InvalidHandle))
		binary.LittleEndian.PutUint32(c1[8:12], uint32(len(origAux)-splitAt))
		binary.LittleEndian.PutUint32(c1[12:16], 0)
		copy(c1[chunkHeaderSize:], origAux[splitAt:])

		oldHandle := hdr.MetaAuxHandle
		hdr.MetaAuxHandle = h0
		hdr.encode(headChunk)
		freeChunkChain(eng.alloc, oldHandle, hint)

		info, err := eng.extractIdemInfoLocked(SlabHandle(ent.HotHandle), hint)
		sp.mu.RUnlock()
		if err != nil {
			t.Fatalf("extractIdemInfoLocked fallback: %v", err)
		}
		if !key128SlicesEqual(info.localKeys, []statestore.Key128{k1}) {
			t.Fatalf("localKeys mismatch: got %v", info.localKeys)
		}
		if info.globalKey == nil || *info.globalKey != gk {
			t.Fatalf("globalKey mismatch: got %+v", info.globalKey)
		}
	})
}

func TestMigratePairedPrevKeyDeleteEmitsOnlyOwnedPrevGlobalKey(t *testing.T) {
	ctx := context.Background()
	clk := sim.NewSimClock(time.UnixMilli(1_760_000_000_000).UTC())
	eng, err := New(
		WithClock(clk),
		WithArenaBytes(16<<20),
		WithMaxOverflowBytes(16<<20),
		WithMaxRuns(128),
		WithAuxMaxEntries(512),
		WithKeyTTL(24*time.Hour),
		WithClaimTTL(24*time.Hour),
	)
	if err != nil {
		t.Fatalf("New: %v", err)
	}
	defer func() { _ = eng.Close() }()

	r1 := makeMetaAuxTestULID(1_760_000_000_000, 10)
	r2 := makeMetaAuxTestULID(1_760_000_000_001, 11)

	localA := makeTestKey128(0xA1)
	localB := makeTestKey128(0xB2)
	localC := makeTestKey128(0xC3)
	globalA := statestore.GlobalKeyRef{Namespace: "acct-p", Key: "global-A"}
	globalB := statestore.GlobalKeyRef{Namespace: "acct-p", Key: "global-B"}
	globalC := statestore.GlobalKeyRef{Namespace: "acct-p", Key: "global-C"}

	// 1. Create R1 with (localA, globalA).
	if _, err := eng.CreateRecord(ctx, statestore.CreateRecordReq{
		ID:     r1,
		Meta:   statestore.RecordMeta{ID: r1, Body: []byte(`{"step":1}`)},
		Events: [][]byte{[]byte(`{"e":1}`)},
		Keys: statestore.RecordKeys{
			LocalKeys: []statestore.Key128{localA},
			GlobalKey: &globalA,
		},
	}); err != nil {
		t.Fatalf("CreateRecord R1: %v", err)
	}

	// 2. Replace R1 with (localB, globalB) -> prevKeys holds (localA -> globalA).
	if _, err := eng.CreateRecord(ctx, statestore.CreateRecordReq{
		ID:              r1,
		Meta:            statestore.RecordMeta{ID: r1, Body: []byte(`{"step":2}`)},
		Events:          [][]byte{[]byte(`{"e":1}`)},
		Keys:            statestore.RecordKeys{LocalKeys: []statestore.Key128{localB}, GlobalKey: &globalB},
		ReplaceIfExists: true,
	}); err != nil {
		t.Fatalf("Replace R1 -> B: %v", err)
	}
	// Seed localB in idem table as live for R1 so the second migration preserves
	// (localB -> globalB) alongside (localA -> globalA).
	nowMS := clk.NowMS()
	sb := eng.idem.stripeForKey(idemKey(localB))
	sb.mu.Lock()
	if _, err := sb.tryPutLocked(idemKey(localB), r1, false, nowMS); err != nil {
		sb.mu.Unlock()
		t.Fatalf("tryPutLocked localB: %v", err)
	}
	sb.mu.Unlock()

	// 3. Replace R1 with (localC, globalC) -> prevKeys holds [(localB -> globalB), (localA -> globalA)].
	if _, err := eng.CreateRecord(ctx, statestore.CreateRecordReq{
		ID:              r1,
		Meta:            statestore.RecordMeta{ID: r1, Body: []byte(`{"step":3}`)},
		Events:          [][]byte{[]byte(`{"e":1}`)},
		Keys:            statestore.RecordKeys{LocalKeys: []statestore.Key128{localC}, GlobalKey: &globalC},
		ReplaceIfExists: true,
	}); err != nil {
		t.Fatalf("Replace R1 -> C: %v", err)
	}

	// 4. Reassign localA in the local key table to a different record R2.
	sa := eng.idem.stripeForKey(idemKey(localA))
	sa.mu.Lock()
	if ent := sa.getActiveLocked(idemKey(localA), nowMS); ent != nil {
		ent.runID = r2
	} else {
		sa.mu.Unlock()
		t.Fatal("expected localA active entry")
	}
	sa.mu.Unlock()

	// 5. Delete R1 and inspect emitted tombstone info:
	//    - GlobalKey must be globalC
	//    - PrevGlobalKeys must contain ONLY globalB (localB tombstoned for R1)
	//      and MUST NOT contain globalA (localA is now owned by R2).
	infos, err := eng.DeleteRecordWithInfo(ctx, statestore.DeleteRecordReq{ID: r1})
	if err != nil {
		t.Fatalf("DeleteRecordWithInfo: %v", err)
	}
	if len(infos) != 1 {
		t.Fatalf("expected 1 DeletedTombstoneInfo, got %d (%+v)", len(infos), infos)
	}
	if infos[0].GlobalKey != globalC {
		t.Fatalf("GlobalKey = %+v, want %+v", infos[0].GlobalKey, globalC)
	}
	if len(infos[0].PrevGlobalKeys) != 1 || infos[0].PrevGlobalKeys[0] != globalB {
		t.Fatalf("PrevGlobalKeys = %+v, want [%+v] (globalA must not be emitted)", infos[0].PrevGlobalKeys, globalB)
	}

	// Verify localB was tombstoned for R1 while localA remains live for R2.
	resB, err := eng.LookupLocalKey(ctx, localB)
	if err != nil || resB.Status != statestore.TTLKeyTombstone || resB.Value != r1 {
		t.Fatalf("LookupLocalKey(localB) = (%+v, %v), want tombstone for R1", resB, err)
	}
	resA, err := eng.LookupLocalKey(ctx, localA)
	if err != nil || resA.Status != statestore.TTLKeyExists || resA.Value != r2 {
		t.Fatalf("LookupLocalKey(localA) = (%+v, %v), want live for R2", resA, err)
	}
}
