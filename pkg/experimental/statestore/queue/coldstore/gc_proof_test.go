package coldstore

import (
	"context"
	"errors"
	"fmt"
	"sync/atomic"
	"testing"
	"time"

	"github.com/inngest/inngest/pkg/experimental/statestore/coldlog"
	"github.com/inngest/inngest/pkg/experimental/statestore/pebblepool"
)

// failApplyBackend fails the next Apply after armed is set.
type failApplyBackend struct {
	IndexBackend
	armed bool
}

var errApplyFailed = errors.New("apply failed")

func (b *failApplyBackend) Apply(fn func(w IndexWriter) error, lsn uint64) error {
	if !b.armed {
		return b.IndexBackend.Apply(fn, lsn)
	}
	b.armed = false
	return b.IndexBackend.Apply(func(w IndexWriter) error {
		if err := fn(w); err != nil {
			return err
		}
		return errApplyFailed
	}, lsn)
}

// failUncommittedIngestBackend fails the next IngestSortedSST without committing.
type failUncommittedIngestBackend struct {
	IndexBackend
	before func()
	fail   bool
}

var errIngestUncommitted = errors.New("ingest failed before commit")

func (b *failUncommittedIngestBackend) IngestSortedSST(ctx context.Context, it pebblepool.EntryIterator, opts pebblepool.IngestOptions) (pebblepool.IngestStats, error) {
	if f := b.before; f != nil {
		b.before = nil
		f()
	}
	if b.fail {
		b.fail = false
		return pebblepool.IngestStats{Committed: false}, errIngestUncommitted
	}
	return b.IndexBackend.IngestSortedSST(ctx, it, opts)
}

// tick runs one GC tick. A deferred tick unlinks in FinalizeRecycledSegments.
func (h *accountingHarness) tick(deferFlush bool) {
	h.t.Helper()
	ctx := context.Background()
	h.clk.Advance(61 * time.Second)
	_, err := h.store.RunMaintenanceGC(ctx, MaintenanceGCConfig{
		RelocateIdleAge: 10 * time.Second,
		DeferFlush:      deferFlush,
	})
	h.must(err)
	if deferFlush {
		_, err = h.store.FinalizeRecycledSegments(ctx)
		h.must(err)
	}
}

func (h *accountingHarness) segments() []uint64 {
	var ids []uint64
	for _, seg := range h.clog.ListSegments() {
		ids = append(ids, seg.SegmentID)
	}
	return ids
}

func (h *accountingHarness) requireMismatches(want uint64) {
	h.t.Helper()
	if got := h.store.Stats().GCCountMismatches; got != want {
		h.t.Errorf("GCCountMismatches=%d, want %d", got, want)
	}
}

// loseCount makes the counts of a segment too low.
func (h *accountingHarness) loseCount(segID uint64) {
	h.store.metaMu.Lock()
	defer h.store.metaMu.Unlock()
	m := h.store.manifests[segID]
	m.LiveCount = 0
	m.LiveBytes = 0
	h.store.manifests[segID] = m
	delete(h.store.pendingSegCounts, segID)
	delete(h.store.flushingSegCounts, segID)
}

func TestGCKeepsReferencedSegmentWithZeroCount(t *testing.T) {
	ctx := context.Background()
	for _, deferFlush := range []bool{false, true} {
		run := func(name string, fn func(t *testing.T, h *accountingHarness)) {
			t.Run(fmt.Sprintf("%s/defer=%v", name, deferFlush), func(t *testing.T) {
				h := newAccountingHarness(t)
				fn(t, h)
			})
		}
		// finish requires that the job survived and that its segment is
		// collected after the job is deleted.
		finish := func(h *accountingHarness) {
			h.t.Helper()
			h.requireMismatches(1)
			h.requireReadable(1)
			h.requireMismatches(1)
			h.del(1)
			h.requireDrained()
		}
		run("row", func(t *testing.T, h *accountingHarness) {
			h.put(1, 0)
			h.put(2, 0)
			h.flush()
			h.seal()
			h.del(2)
			h.loseCount(1)
			h.tick(deferFlush)
			h.requireExact("after repair")
			finish(h)
		})
		run("row without manifest", func(t *testing.T, h *accountingHarness) {
			h.put(1, 0)
			h.flush()
			h.seal()
			h.store.metaMu.Lock()
			delete(h.store.manifests, 1)
			h.store.metaMu.Unlock()
			h.tick(deferFlush)
			h.requireExact("after repair")
			finish(h)
		})
		run("pending copy", func(t *testing.T, h *accountingHarness) {
			h.put(1, 0)
			h.seal()
			h.loseCount(1)
			h.tick(deferFlush)
			h.requireExact("after repair")
			finish(h)
		})
		run("flushing copy", func(t *testing.T, h *accountingHarness) {
			h.put(1, 0)
			h.seal()
			h.hook.before = func() {
				h.loseCount(1)
				h.tick(deferFlush)
				h.requireExact("after repair")
			}
			h.flush()
			finish(h)
		})
		run("copy that becomes a row during the proof", func(t *testing.T, h *accountingHarness) {
			h.put(1, 0)
			h.seal()
			h.hook.started = func() {
				h.store.metaMu.Lock()
				live := h.store.flushingExact[exactKey{queueID: 1, itemKey: makeTestItemKey(1), enqueueSeq: 1}] != nil
				h.store.metaMu.Unlock()
				if !live {
					t.Error("the copy left memory before its row committed")
				}
			}
			h.hook.after = func(err error) error {
				// The row is committed, and the ingest did not retire its copy.
				h.loseCount(1)
				h.tick(deferFlush)
				return err
			}
			h.flush()
			if len(h.segments()) != 1 {
				t.Fatal("GC unlinked the segment of a live job")
			}
			h.tick(deferFlush)
			finish(h)
		})
		run("canceled row", func(t *testing.T, h *accountingHarness) {
			for id := uint64(1); id <= 20; id++ {
				h.put(id, accountingGroup)
			}
			h.flush()
			h.seal()
			h.must(h.store.BulkCancel(ctx, 1, 20))
			// A swept mark hides the canceled rows from the cancel sweep.
			h.store.metaMu.Lock()
			h.store.sweptCancelSeq[1] = 20
			h.store.metaMu.Unlock()
			h.loseCount(1)
			h.tick(deferFlush)
			h.requireMismatches(1)
			h.gc(4)
			if ids := h.segments(); len(ids) != 0 {
				t.Errorf("canceled rows keep segments %v", ids)
			}
			var rows int
			low, up := familyBounds(FamilyExactItem)
			h.must(h.store.scanRange(low, up, func(_, _ []byte) error {
				rows++
				return nil
			}))
			if rows != 0 {
				t.Errorf("%d canceled rows remain", rows)
			}
		})
		run("relocation with a failed delete", func(t *testing.T, h *accountingHarness) {
			fail := &failApplyBackend{IndexBackend: h.store.index}
			h.store.index = fail
			for id := uint64(1); id <= 20; id++ {
				h.put(id, 0)
			}
			h.flush()
			h.seal()
			h.store.beforeRelocApplyHook = func(context.Context, uint64, []uint64) error {
				h.store.beforeRelocApplyHook = nil
				fail.armed = true
				if err := h.store.DeleteItem(ctx, 1, 5000, makeTestItemKey(1), 1); !errors.Is(err, errApplyFailed) {
					t.Errorf("delete error %v, want %v", err, errApplyFailed)
				}
				return nil
			}
			_, err := h.store.relocateSegment(ctx, 1, deferFlush)
			h.must(err)
			_, err = h.store.FinalizeRecycledSegments(ctx)
			h.must(err)
			h.requireExact("after relocation")
			for id := uint64(2); id <= 20; id++ {
				h.del(id)
			}
			finish(h)
		})
	}
}

func TestAbortedRelocationKeepsReferencedDestination(t *testing.T) {
	ctx := context.Background()
	h := newAccountingHarness(t)
	h.put(1, 0)
	h.flush()
	h.seal()
	errAbort := errors.New("abort")
	var dst uint64
	h.store.beforeRelocApplyHook = func(_ context.Context, _ uint64, dstIDs []uint64) error {
		h.store.beforeRelocApplyHook = nil
		dst = dstIDs[0]
		handle, err := h.clog.BeginRelocate(dst)
		h.must(err)
		defer handle.Abort()
		h.must(handle.ForEachRecord(func(ref coldlog.PayloadRef, _ uint64, _, _ []byte) error {
			h.store.metaMu.Lock()
			defer h.store.metaMu.Unlock()
			h.store.pendingExact[exactKey{queueID: 1, itemKey: makeTestItemKey(1), enqueueSeq: 1}] = &ColdItem{
				QueueID:    1,
				AtMS:       5000,
				ItemKey:    makeTestItemKey(1),
				EnqueueSeq: 1,
				WALSeq:     1,
				EncodedLen: 700,
				Ref:        ref,
			}
			return nil
		}))
		return errAbort
	}
	if _, err := h.store.RelocateSegment(ctx, 1); !errors.Is(err, errAbort) {
		t.Fatalf("relocate error %v, want %v", err, errAbort)
	}
	if _, ok := h.clog.SegmentInfo(dst); !ok {
		t.Fatal("the aborted relocation unlinked a segment that a pending copy references")
	}
	h.requireMismatches(1)
	if m, _ := h.store.SegmentManifest(dst); m.LiveCount != 1 {
		t.Fatalf("destination LiveCount=%d, want 1", m.LiveCount)
	}
}

func TestGCKeepsUnreadableSegment(t *testing.T) {
	h := newAccountingHarness(t)
	h.put(1, 0)
	h.flush()
	h.seal()
	h.del(1)
	info, ok := h.clog.SegmentInfo(1)
	if !ok {
		t.Fatal("missing segment 1")
	}
	rotOff := int64(coldlog.HeaderSize + 100)
	if info.MetaIndexLen > 0 {
		// v2 dead-segment verification reads only the Meta Index Block.
		rotOff = int64(info.MetaIndexOff) + 4
	}
	h.fs.InjectBitRot("seg-000001.dat", rotOff, 0x04)
	_, err := h.store.RunMaintenanceGC(context.Background(), MaintenanceGCConfig{})
	if !errors.Is(err, coldlog.ErrColdHalted) {
		t.Fatalf("gc error %v, want %v", err, coldlog.ErrColdHalted)
	}
	if ids := h.segments(); len(ids) != 1 {
		t.Fatalf("segments %v, want the unreadable segment", ids)
	}
	h.requireMismatches(1)
}

// GC keeps a segment whose record does not name an item, and it collects the
// other dead segments.
func TestGCSkipsSegmentWithUnknownRecord(t *testing.T) {
	h := newAccountingHarness(t)
	_, err := h.clog.Append(StreamKindImmediate, 1, 0, []byte("unknown"), []byte("payload"))
	h.must(err)
	_, _, err = h.clog.Seal(StreamKindImmediate)
	h.must(err)
	h.put(1, 0)
	h.flush()
	h.seal()
	h.del(1)
	h.tick(false)
	if ids := h.segments(); fmt.Sprint(ids) != "[1]" {
		t.Fatalf("segments %v, want [1]", ids)
	}
	h.requireMismatches(1)
}

func TestGCReportsManifestOfMissingSegmentWithLiveItems(t *testing.T) {
	h := newAccountingHarness(t)
	h.put(1, 0)
	h.flush()
	h.seal()
	_, err := h.clog.MarkEligibleForRecycle(1)
	h.must(err)
	h.tick(false)
	h.tick(false)
	h.requireMismatches(1)
}

func TestGCProofBudgetLeavesSegmentsForNextTick(t *testing.T) {
	h := newAccountingHarness(t)
	for id := uint64(1); id <= 3; id++ {
		h.put(id, 0)
		h.flush()
		h.seal()
		h.del(id)
	}
	info, _ := h.clog.SegmentInfo(1)
	dead, err := h.store.proveDeadSegments(context.Background(), []uint64{3, 2, 1}, proveSegmentReadBytes(info)+1)
	h.must(err)
	if fmt.Sprint(dead) != "[1 2]" {
		t.Fatalf("first tick proved %v, want [1 2]", dead)
	}
	h.requireDrained()
	h.requireMismatches(0)
}

// GC proves and queues segment 2, and the process stops before the unlink.
func TestReopenBetweenProofAndUnlink(t *testing.T) {
	h := newAccountingHarness(t)
	h.put(1, 0)
	h.flush()
	h.seal()
	h.put(2, 0)
	h.flush()
	h.seal()
	h.del(2)
	h.loseCount(1)
	h.clk.Advance(61 * time.Second)
	_, err := h.store.RunMaintenanceGC(context.Background(), MaintenanceGCConfig{DeferFlush: true})
	h.must(err)
	if n := len(h.store.pendingDeferredRecycles); n != 1 {
		t.Fatalf("%d deferred segments, want 1", n)
	}
	h.reopen()
	h.requireExact("after reopen")
	h.requireReadable(1)
	h.del(1)
	h.requireDrained()
}

// A removal during the proof must not leave a count that is too high, because
// GC then never collects a dense segment.
func TestRemovalDuringProofLeavesNoExtraCount(t *testing.T) {
	ctx := context.Background()
	const items = 6
	removals := map[string]func(h *accountingHarness){
		"delete": func(h *accountingHarness) { h.del(1) },
		"batch delete": func(h *accountingHarness) {
			var batch []ColdItem
			for id := uint64(1); id <= 3; id++ {
				batch = append(batch, ColdItem{
					QueueID:    1,
					AtMS:       5000,
					ItemKey:    makeTestItemKey(id),
					EnqueueSeq: id,
				})
			}
			ok, err := h.store.TryDeleteIndexedBatch(ctx, batch, 100, nil)
			h.must(err)
			if !ok {
				for _, it := range batch {
					h.del(it.EnqueueSeq)
				}
			}
		},
		"delete all": func(h *accountingHarness) {
			for id := uint64(1); id <= items; id++ {
				h.del(id)
			}
		},
		"group cancel": func(h *accountingHarness) {
			h.must(h.store.CancelGroup(ctx, 0, makeTestGroupID(accountingGroup), items))
		},
		"flush": func(h *accountingHarness) { h.flush() },
		"new copy": func(h *accountingHarness) {
			h.put(1, accountingGroup)
			h.flush()
		},
	}
	for name, remove := range removals {
		for _, pending := range []bool{false, true} {
			for _, missing := range []bool{false, true} {
				t.Run(fmt.Sprintf("%s/pending=%v/manifest missing=%v", name, pending, missing), func(t *testing.T) {
					h := newAccountingHarness(t)
					for id := uint64(1); id <= items; id++ {
						h.put(id, accountingGroup)
					}
					if !pending {
						h.flush()
					}
					h.seal()
					h.loseCount(1)
					if missing {
						h.store.metaMu.Lock()
						delete(h.store.manifests, 1)
						h.store.metaMu.Unlock()
					}
					info, ok := h.clog.SegmentInfo(1)
					if !ok {
						t.Fatal("no segment 1")
					}
					_, err := h.store.proveSegmentDead(info, func(visit func(exactKey) error) error {
						for id := uint64(1); id <= items; id++ {
							h.must(visit(exactKey{queueID: 1, itemKey: makeTestItemKey(id), enqueueSeq: id}))
						}
						remove(h)
						return nil
					})
					h.must(err)
					h.store.metaMu.Lock()
					m := h.store.manifests[1]
					h.store.metaMu.Unlock()
					refMap := make(map[coldlog.PayloadRef]ColdItem)
					for id := uint64(1); id <= items; id++ {
						if err := h.store.collectSegmentReferences(exactKey{queueID: 1, itemKey: makeTestItemKey(id), enqueueSeq: id}, 1, refMap); err != nil {
							t.Fatal(err)
						}
					}
					refs := uint32(len(refMap))
					if m.LiveCount > refs || m.LiveBytes > uint64(refs)*1000 {
						t.Fatalf("LiveCount=%d LiveBytes=%d for %d references", m.LiveCount, m.LiveBytes, refs)
					}
					h.gc(3)
					for id := uint64(1); id <= items; id++ {
						if _, ok, err := h.store.LookupExactItem(ctx, 1, makeTestItemKey(id), id); err != nil {
							t.Fatal(err)
						} else if ok {
							h.requireReadable(id)
						}
						h.del(id)
					}
					h.requireDrained()
				})
			}
		}
	}
}

// A count that is too high keeps the segment only until relocation reads it.
func TestGCFreesSegmentWithTooHighCount(t *testing.T) {
	const items = 40
	for name, live := range map[string]uint64{"no live items": 0, "one live item": 1, "dense": items - 2} {
		for _, extra := range []uint32{1, 3} {
			t.Run(fmt.Sprintf("%s/extra=%d", name, extra), func(t *testing.T) {
				h := newAccountingHarness(t)
				for id := uint64(1); id <= items; id++ {
					h.put(id, 0)
				}
				h.flush()
				h.seal()
				h.store.metaMu.Lock()
				m := h.store.manifests[1]
				m.LiveCount += extra
				m.LiveBytes += uint64(extra) * 700
				h.store.manifests[1] = m
				h.store.metaMu.Unlock()
				for id := live + 1; id <= items; id++ {
					h.del(id)
				}
				h.gc(8)
				for id := uint64(1); id <= live; id++ {
					if _, ok, err := h.store.LookupExactItem(context.Background(), 1, makeTestItemKey(id), id); err != nil || !ok {
						t.Fatalf("lookup item %d: found=%v err=%v", id, ok, err)
					}
					h.del(id)
				}
				h.gc(8)
				if ids := h.segments(); len(ids) != 0 {
					t.Fatalf("segments %v remain", ids)
				}
			})
		}
	}
}

// Deletes after a repair lower the count to zero and not below it.
func TestDeletesAfterRepairDoNotUnderflow(t *testing.T) {
	h := newAccountingHarness(t)
	const items = 5
	for id := uint64(1); id <= items; id++ {
		h.put(id, 0)
	}
	h.flush()
	h.seal()
	h.loseCount(1)
	h.del(1)
	h.del(2)
	h.tick(false)
	h.requireExact("after repair")
	if m, _ := h.store.SegmentManifest(1); m.DeadCount != 2 {
		t.Fatalf("DeadCount=%d after repair, want 2", m.DeadCount)
	}
	for id := uint64(3); id <= items; id++ {
		h.del(id)
		h.requireExact("after delete")
		m, ok := h.store.SegmentManifest(1)
		if ok && (m.LiveCount > items || m.LiveBytes > items*1000 || m.DeadCount > items) {
			t.Fatalf("counts wrapped %+v", m)
		}
	}
	h.requireDrained()
}

// GC reads and reports a referenced segment one time, and the segment does not
// use the read budget of later ticks.
func TestGCReadsReferencedSegmentOnce(t *testing.T) {
	h := newAccountingHarness(t)
	for id := uint64(1); id <= 3; id++ {
		h.put(id, 0)
		h.flush()
		h.seal()
	}
	h.loseCount(1)
	h.del(2)
	h.del(3)
	info, _ := h.clog.SegmentInfo(1)
	dead, err := h.store.proveDeadSegments(context.Background(), []uint64{1, 2, 3}, proveSegmentReadBytes(info))
	h.must(err)
	if len(dead) != 0 {
		t.Fatalf("first tick proved %v, want none", dead)
	}
	h.requireMismatches(1)
	h.gc(5)
	h.requireMismatches(1)
	if ids := h.segments(); fmt.Sprint(ids) != "[1]" {
		t.Fatalf("segments %v, want [1]", ids)
	}
	h.requireReadable(1)
}

// A segment can contain two records of one item. The row references the second
// record, and the check of the first record must also keep the segment.
func TestGCKeepsRowAtOtherOffsetOfSameSegment(t *testing.T) {
	for _, relocate := range []bool{false, true} {
		t.Run(fmt.Sprintf("relocate=%v", relocate), func(t *testing.T) {
			h := newAccountingHarness(t)
			h.put(1, 0)
			h.flush()
			h.put(1, 0)
			h.flush()
			h.seal()
			if ids := h.segments(); fmt.Sprint(ids) != "[1]" {
				t.Fatalf("segments %v, want [1]", ids)
			}
			h.loseCount(1)
			if relocate {
				_, err := h.store.RelocateSegment(context.Background(), 1)
				h.must(err)
				h.requireMismatches(0)
				if m, ok := h.store.SegmentManifest(1); ok {
					t.Fatalf("the relocated segment still has a manifest %+v", m)
				}
			} else {
				h.tick(false)
				h.requireMismatches(1)
			}
			h.requireExact("after the check")
			h.requireReadable(1)
			h.del(1)
			h.requireDrained()
		})
	}
}

// A stale order row does not reference its segment, so it cannot keep the file.
func TestStaleOrderRowDoesNotKeepSegment(t *testing.T) {
	h := newAccountingHarness(t)
	h.put(1, 0)
	h.flush()
	h.seal()
	var kBuf [OrderKeyLen]byte
	key := EncodeOrderKey(&kBuf, 1, 5000, makeTestItemKey(1))
	val, ok, err := h.store.index.Get(key)
	h.must(err)
	if !ok {
		t.Fatal("no order row")
	}
	h.del(1)
	h.must(h.store.index.Apply(func(w IndexWriter) error { return w.Set(key, val) }, 0))
	h.gc(2)
	if ids := h.segments(); len(ids) != 0 {
		t.Fatalf("segments %v remain", ids)
	}
	h.requireMismatches(0)
}

// An SST build drops the count of a canceled copy and keeps the copy in memory
// until the build ends. A proof at that time must not count the copy again.
func TestGCDuringIngestIgnoresCanceledCopy(t *testing.T) {
	h := newAccountingHarness(t)
	h.put(1, accountingGroup)
	h.seal()
	h.hook.before = func() {
		h.store.metaMu.Lock()
		defer h.store.metaMu.Unlock()
		h.store.groupCancels[GroupIDHash64(makeTestGroupID(accountingGroup))] = 1
	}
	h.hook.after = func(err error) error {
		dead, perr := h.store.proveSegmentFileDead(context.Background(), 1)
		h.must(perr)
		if dead {
			t.Error("the proof did not wait for the end of the build")
		}
		return err
	}
	h.flush()
	h.requireExact("after the build")
	h.requireMismatches(0)
	h.requireDrained()
}

// A delete that is still active during a relocation keeps the file, and the
// count is not wrong.
func TestRelocationKeepsSegmentOfActiveDelete(t *testing.T) {
	h := newAccountingHarness(t)
	for id := uint64(1); id <= 3; id++ {
		h.put(id, 0)
	}
	h.flush()
	h.seal()
	ek := exactKey{queueID: 1, itemKey: makeTestItemKey(1), enqueueSeq: 1}
	h.store.metaMu.Lock()
	h.store.inFlightDeleted[ek] = inFlightDeleteState{
		count:  1,
		maxGen: h.store.metaMutationGen + 1,
	}
	h.store.metaMu.Unlock()
	_, err := h.store.RelocateSegment(context.Background(), 1)
	h.must(err)
	if _, ok := h.clog.SegmentInfo(1); !ok {
		t.Fatal("the relocation unlinked a segment that a row references")
	}
	h.requireMismatches(0)
	h.store.metaMu.Lock()
	delete(h.store.inFlightDeleted, ek)
	h.store.metaMu.Unlock()
	h.requireExact("after relocation")
	for id := uint64(1); id <= 3; id++ {
		h.del(id)
	}
	h.requireDrained()
}

// Single-Cut interaction: a pre-cut row whose delete is deferred in activeCut.deletes
// still lives in Pebble 0x7B and is required on disk for crash recovery until
// CommitCheckpointCut runs. Even if its manifest LiveCount drifts to 0 (or is
// deleted), C11 must keep the segment, repair its manifest, and report a mismatch.
func TestGCKeepsSingleCutDeferredDeleteSegment(t *testing.T) {
	ctx := context.Background()
	for _, deferFlush := range []bool{false, true} {
		for _, dropManifest := range []bool{false, true} {
			t.Run(fmt.Sprintf("defer=%v/dropManifest=%v", deferFlush, dropManifest), func(t *testing.T) {
				h := newAccountingHarness(t)
				h.put(1, 0)
				h.flush()
				h.seal()

				// Activate Single-Cut at durableCutSeq=10 so item 1 (EnqueueSeq=1)
				// is a pre-cut row whose delete is deferred.
				h.store.EnableSingleCut(10)
				h.del(1)

				// Confirm item 1 is logically hidden by activeCut.deletes, while
				// Pebble 0x7B still holds the pre-cut row for crash recovery.
				if _, ok, err := h.store.LookupExactItem(ctx, 1, makeTestItemKey(1), 1); err != nil || ok {
					t.Fatalf("expected deferred-deleted item 1 hidden from logical lookup: ok=%v err=%v", ok, err)
				}

				if dropManifest {
					h.store.metaMu.Lock()
					delete(h.store.manifests, 1)
					h.store.metaMu.Unlock()
				} else {
					h.loseCount(1)
				}

				h.tick(deferFlush)
				if ids := h.segments(); fmt.Sprint(ids) != "[1]" {
					t.Fatalf("GC deleted segment holding deferred-delete pre-cut row: segments=%v", ids)
				}
				h.requireMismatches(1)
				if m, ok := h.store.SegmentManifest(1); !ok || m.LiveCount != 1 {
					t.Fatalf("manifest after repair: ok=%v m=%+v, want LiveCount=1", ok, m)
				}

				// Simulate crash before checkpoint commit: reopen drops volatile
				// activeCut.deletes, and pre-cut item 1 must still be readable.
				h.reopen()
				h.requireReadable(1)

				// Now commit the deferred delete via Single-Cut checkpoint and verify
				// GC cleanly recycles segment 1 once Pebble 0x7B is deleted.
				h.store.EnableSingleCut(10)
				h.del(1)
				cut, err := h.store.BeginCheckpointCut(11)
				h.must(err)
				h.must(h.store.CommitCheckpointCut(ctx, cut))
				h.tick(deferFlush)
				if ids := h.segments(); len(ids) != 0 {
					t.Fatalf("segment remained after CommitCheckpointCut + GC: %v", ids)
				}
			})
		}
	}
}

// Single-Cut interaction: an overlay rewrite in activeCut.rewrites or
// inFlightCut.rewrites holds a live PayloadRef on a sealed segment before
// CommitCheckpointCut writes 0x7B. Even if manifest LiveCount and segRefs are
// corrupted, C11 must verify overlay rewrites and keep the segment intact.
func TestGCKeepsSingleCutOverlayRewriteSegment(t *testing.T) {
	ctx := context.Background()
	for _, deferFlush := range []bool{false, true} {
		for _, inFlight := range []bool{false, true} {
			t.Run(fmt.Sprintf("defer=%v/inFlight=%v", deferFlush, inFlight), func(t *testing.T) {
				h := newAccountingHarness(t)
				h.put(1, 0)
				h.flush()
				h.seal()

				h.store.EnableSingleCut(10)
				rewrittenPayload := makePayload(101, 700)
				_, err := h.store.PutDirectCold(ctx, SpillEntry{
					QueueID:    1,
					AtMS:       6000,
					ItemKey:    makeTestItemKey(1),
					EnqueueSeq: 1,
					MutSeq:     11,
					WALSeq:     11,
					Payload:    rewrittenPayload,
				})
				h.must(err)
				h.seal()

				var cut CheckpointCut
				if inFlight {
					cut, err = h.store.BeginCheckpointCut(11)
					h.must(err)
				}

				// Corrupt segment 2's manifest AND segRefs so GC's fast filter
				// passes segment 2 into proveDeadSegments.
				h.loseCount(2)
				h.store.metaMu.Lock()
				if h.store.activeCut != nil {
					delete(h.store.activeCut.segRefs, 2)
				}
				if h.store.inFlightCut != nil {
					delete(h.store.inFlightCut.segRefs, 2)
				}
				h.store.metaMu.Unlock()

				h.tick(deferFlush)
				if _, ok := h.clog.SegmentInfo(2); !ok {
					t.Fatal("GC unlinked segment referenced by Single-Cut overlay rewrite")
				}
				h.requireMismatches(1)
				if m, ok := h.store.SegmentManifest(2); !ok || m.LiveCount != 1 {
					t.Fatalf("seg 2 manifest after repair: ok=%v m=%+v, want LiveCount=1", ok, m)
				}

				if !inFlight {
					cut, err = h.store.BeginCheckpointCut(11)
					h.must(err)
				}
				h.must(h.store.CommitCheckpointCut(ctx, cut))

				// Verify rewritten payload in seg 2 is readable and old seg 1 recycles.
				h.gc(4)
				if ids := h.segments(); fmt.Sprint(ids) != "[2]" {
					t.Fatalf("after commit + GC segments=%v, want [2]", ids)
				}
				it, ok, err := h.store.LookupExactItem(ctx, 1, makeTestItemKey(1), 1)
				if err != nil || !ok {
					t.Fatalf("lookup rewritten item: ok=%v err=%v", ok, err)
				}
				lease, err := h.store.ReadPayloadBatch(ctx, 1, []coldlog.PayloadRef{it.Ref})
				h.must(err)
				gotPayload := string(lease.Payload(0))
				lease.Release()
				if gotPayload != string(rewrittenPayload) {
					t.Fatalf("rewritten payload mismatch")
				}

				// Drain completely.
				h.del(1)
				cut2, err := h.store.BeginCheckpointCut(12)
				h.must(err)
				h.must(h.store.CommitCheckpointCut(ctx, cut2))
				h.gc(4)
				if ids := h.segments(); len(ids) != 0 {
					t.Fatalf("segments %v remained after drain", ids)
				}
			})
		}
	}
}

// Single-Cut interaction: when a single segment holds both a pre-cut Pebble 0x7B
// copy (offset A) and an uncommitted Single-Cut overlay rewrite of the same
// exactKey (offset B), proveSegmentDead must count BOTH distinct PayloadRefs so
// CommitCheckpointCut's decrement of offset A leaves LiveCount == 1 (not 0).
func TestGCRepairsTwoCopiesSameSegmentSingleCut(t *testing.T) {
	ctx := context.Background()
	h := newAccountingHarness(t)
	h.put(1, 0)
	h.flush()
	// Do NOT seal seg 1 yet so the Single-Cut rewrite lands on the same segment.
	h.store.EnableSingleCut(10)
	rewrittenPayload := makePayload(202, 700)
	_, err := h.store.PutDirectCold(ctx, SpillEntry{
		QueueID:    1,
		AtMS:       6000,
		ItemKey:    makeTestItemKey(1),
		EnqueueSeq: 1,
		MutSeq:     11,
		WALSeq:     11,
		Payload:    rewrittenPayload,
	})
	h.must(err)
	h.seal()
	if ids := h.segments(); fmt.Sprint(ids) != "[1]" {
		t.Fatalf("expected both copies on segment 1, got segments=%v", ids)
	}

	h.loseCount(1)
	h.store.metaMu.Lock()
	delete(h.store.activeCut.segRefs, 1)
	h.store.metaMu.Unlock()

	h.tick(false)
	h.requireMismatches(1)
	if m, ok := h.store.SegmentManifest(1); !ok || m.LiveCount != 2 {
		t.Fatalf("seg 1 manifest after repair: ok=%v m=%+v, want LiveCount=2", ok, m)
	}

	cut, err := h.store.BeginCheckpointCut(11)
	h.must(err)
	h.must(h.store.CommitCheckpointCut(ctx, cut))
	if m, ok := h.store.SegmentManifest(1); !ok || m.LiveCount != 1 {
		t.Fatalf("seg 1 manifest after CommitCheckpointCut: ok=%v m=%+v, want LiveCount=1", ok, m)
	}

	// Next GC tick must keep seg 1 with NO second mismatch.
	h.tick(false)
	h.requireMismatches(1)
	it, ok, err := h.store.LookupExactItem(ctx, 1, makeTestItemKey(1), 1)
	if err != nil || !ok {
		t.Fatalf("lookup rewritten item: ok=%v err=%v", ok, err)
	}
	lease, err := h.store.ReadPayloadBatch(ctx, 1, []coldlog.PayloadRef{it.Ref})
	h.must(err)
	got := string(lease.Payload(0))
	lease.Release()
	if got != string(rewrittenPayload) {
		t.Fatalf("rewritten payload mismatch")
	}

	h.del(1)
	cut2, err := h.store.BeginCheckpointCut(12)
	h.must(err)
	h.must(h.store.CommitCheckpointCut(ctx, cut2))
	h.gc(4)
	if ids := h.segments(); len(ids) != 0 {
		t.Fatalf("segments %v remained after drain", ids)
	}
}

// An in-flight TryDeleteIndexedBatch commits Pebble deletes before updating the
// in-memory manifest. proveSegmentDead must bail out while an indexedAck is
// pending on segID so it never repairs against a mid-commit view.
func TestGCProofBailsOutDuringPendingIndexedAck(t *testing.T) {
	h := newAccountingHarness(t)
	h.put(1, 0)
	h.put(2, 0)
	h.flush()
	h.seal()
	info, ok := h.clog.SegmentInfo(1)
	if !ok {
		t.Fatal("missing segment 1")
	}

	ack := &indexedAck{
		segments: map[uint64]ackSegment{1: {count: 1, bytes: 700}},
	}
	h.store.metaMu.Lock()
	if h.store.indexedAcks == nil {
		h.store.indexedAcks = make(map[*indexedAck]struct{})
	}
	h.store.indexedAcks[ack] = struct{}{}
	h.store.metaMu.Unlock()

	called := false
	dead, err := h.store.proveSegmentDead(info, func(func(exactKey) error) error {
		called = true
		return nil
	})
	h.must(err)
	if dead || called {
		t.Fatalf("proveSegmentDead did not bail out during pending indexedAck: dead=%v called=%v", dead, called)
	}
	h.requireMismatches(0)

	h.store.metaMu.Lock()
	delete(h.store.indexedAcks, ack)
	h.store.metaMu.Unlock()
	h.del(1)
	h.del(2)
	h.requireDrained()
}

// Regression test for keep_order_example (3-version failed-ingest order row):
//  1. Version 1 (seq=1) enters Flush 1.
//  2. While Flush 1 is in flight, versions 2 (seq=2, group=20) and 3 (seq=3, group=30)
//     arrive with the same (QueueID, AtMS, ItemKey); version 3 is canceled,
//     clearing pendingByQueue[1][ok].
//  3. Flush 1 fails without committing and rolls version 1 back into pendingExact,
//     setting pendingByQueue[1][ok] = v1 even though pendingExact has {v1, v2}.
//  4. Flush 2 builds an SST whose 0x79 order row is v2 (highest EnqueueSeq=2).
//     Before Flush 2 ingests, v2 is canceled while v1 stays live.
//  5. Post-build filtering must exclude v2's 0x79 order row (and repair 0x7A)
//     instead of letting lower live v1 in flushingByQueue keep v2's orphaned
//     order row without its 0x7B exact row.
func TestFailedIngestThreeVersionsNoOrphanedOrderRow(t *testing.T) {
	ctx := context.Background()
	var failBackend *failUncommittedIngestBackend
	th := newTestHarness(t, true, 64<<10, coldlog.ReadBufferPoolConfig{MaxNodeBytes: 8 << 20}, func(c *Config) {
		c.DeferAutoSSTFlush = true
		failBackend = &failUncommittedIngestBackend{IndexBackend: NewPebbleBackend(c.Pebble)}
		c.Index = failBackend
	})
	defer th.close()

	const (
		qID  = uint64(1)
		atMS = int64(5000)
		grp2 = uint64(20)
		grp3 = uint64(30)
	)
	itemKey := makeTestItemKey(1)
	putVer := func(seq, grp uint64) {
		t.Helper()
		_, err := th.store.PutDirectCold(ctx, SpillEntry{
			QueueID:    qID,
			AtMS:       atMS,
			ItemKey:    itemKey,
			EnqueueSeq: seq,
			WALSeq:     seq,
			GroupID:    makeTestGroupID(grp),
			Payload:    makePayload(seq, 700),
		})
		if err != nil {
			t.Fatalf("put v%d: %v", seq, err)
		}
	}

	// Step 1: Version 1 enters Flush 1.
	putVer(1, 0)
	failBackend.before = func() {
		// Step 2: Versions 2 and 3 arrive into pendingExact while Flush 1 is active,
		// and version 3 is canceled (removing ok from pendingByQueue).
		putVer(2, grp2)
		putVer(3, grp3)
		if err := th.store.FlushAndSeal(ctx); err != nil {
			t.Fatalf("flush and seal v2/v3: %v", err)
		}
		if err := th.store.CancelGroup(ctx, 0, makeTestGroupID(grp3), 3); err != nil {
			t.Fatalf("cancel v3: %v", err)
		}
	}
	// Step 3: Flush 1 fails without committing, rolling v1 back into pendingByQueue.
	failBackend.fail = true
	if _, err := th.store.FlushPendingSST(ctx); !errors.Is(err, errIngestUncommitted) {
		t.Fatalf("Flush 1 error = %v, want %v", err, errIngestUncommitted)
	}

	// Confirm the precondition: pendingExact has {v1, v2} and pendingByQueue
	// restored surviving v2 when v3 was canceled (P1-4), so Flush 1 rolling back
	// v1 keeps v2 as the highest orderKey winner.
	th.store.metaMu.Lock()
	curByQ := th.store.pendingByQueue[qID][orderKey{queueID: qID, atMS: atMS, itemKey: itemKey}]
	pendLen := len(th.store.pendingExact)
	th.store.metaMu.Unlock()
	if pendLen != 2 || curByQ == nil || curByQ.EnqueueSeq != 2 {
		t.Fatalf("precondition mismatch: pendingExact=%d pendingByQueue=%+v", pendLen, curByQ)
	}

	// Step 4: Flush 2 builds SST with 0x79(ok) -> v2; before ingest, cancel v2.
	failBackend.before = func() {
		if err := th.store.CancelGroup(ctx, 0, makeTestGroupID(grp2), 2); err != nil {
			t.Fatalf("cancel v2: %v", err)
		}
	}
	if _, err := th.store.FlushPendingSST(ctx); err != nil {
		t.Fatalf("Flush 2 failed: %v", err)
	}

	// Step 5: Verify no orphaned 0x79 order row for canceled v2 exists in Pebble
	// and 0x7A eligibility matches physical 0x79 rows (0).
	var oBuf [OrderKeyLen]byte
	if rawO, okO, err := th.store.index.Get(EncodeOrderKey(&oBuf, qID, atMS, itemKey)); err != nil {
		t.Fatalf("get order key: %v", err)
	} else if okO {
		ov, derr := DecodeOrderVal(rawO)
		t.Fatalf("orphaned 0x79 order row survived failed-ingest 3-version race: ok=%v ov=%+v derr=%v", okO, ov, derr)
	}
	var eBuf [EligibilityKeyLen]byte
	if rawE, okE, err := th.store.index.Get(EncodeEligibilityKey(&eBuf, atMS, qID)); err != nil {
		t.Fatalf("get eligibility key: %v", err)
	} else if okE {
		cnt, minS, maxS, derr := DecodeEligibilityVal(rawE)
		t.Fatalf("orphaned 0x7A eligibility row survived: cnt=%d min=%d max=%d derr=%v", cnt, minS, maxS, derr)
	}

	// Delete v1, prune cancel tombstones via GC, reopen, and verify ScanDueOrder
	// never resurrects canceled v2 and disk drains to 0.
	if err := th.store.DeleteItem(ctx, qID, atMS, itemKey, 1); err != nil {
		t.Fatalf("delete v1: %v", err)
	}
	for range 6 {
		th.clk.Advance(61 * time.Second)
		if _, err := th.store.RunMaintenanceGC(ctx, MaintenanceGCConfig{
			SealIdleAge:     time.Second,
			RelocateIdleAge: 10 * time.Second,
		}); err != nil {
			t.Fatalf("gc: %v", err)
		}
	}
	if err := th.store.FlushIndex(ctx); err != nil {
		t.Fatalf("flush index: %v", err)
	}
	cfg := th.store.cfg
	if err := th.store.Close(); err != nil {
		t.Fatalf("close: %v", err)
	}
	reopened, err := Open(cfg)
	if err != nil {
		t.Fatalf("reopen: %v", err)
	}
	th.store = reopened

	scanned, err := th.store.ScanDueOrder(ctx, qID, atMS+1, 10)
	if err != nil {
		t.Fatalf("ScanDueOrder: %v", err)
	}
	if len(scanned) != 0 {
		t.Fatalf("ScanDueOrder resurrected canceled item after reopen: %+v", scanned)
	}
	if ds := th.store.DiskStats(); ds.TotalSegmentBytes != 0 {
		t.Fatalf("segments remain after drain: %+v", ds)
	}
}

// Companion test for keep_order_example: when pendingExact holds {v1, v2} with
// pendingByQueue missing ok (because v3 was deleted before flush), canceling
// lower v1 during the flush must still preserve live higher v2's 0x79 order row.
func TestFailedIngestThreeVersionsKeepsLiveHigherOrderRow(t *testing.T) {
	ctx := context.Background()
	var failBackend *failUncommittedIngestBackend
	th := newTestHarness(t, true, 64<<10, coldlog.ReadBufferPoolConfig{MaxNodeBytes: 8 << 20}, func(c *Config) {
		c.DeferAutoSSTFlush = true
		failBackend = &failUncommittedIngestBackend{IndexBackend: NewPebbleBackend(c.Pebble)}
		c.Index = failBackend
	})
	defer th.close()

	const (
		qID  = uint64(1)
		atMS = int64(5000)
		grp1 = uint64(10)
		grp3 = uint64(30)
	)
	itemKey := makeTestItemKey(1)
	putVer := func(seq, grp uint64) {
		t.Helper()
		_, err := th.store.PutDirectCold(ctx, SpillEntry{
			QueueID:    qID,
			AtMS:       atMS,
			ItemKey:    itemKey,
			EnqueueSeq: seq,
			WALSeq:     seq,
			GroupID:    makeTestGroupID(grp),
			Payload:    makePayload(seq, 700),
		})
		if err != nil {
			t.Fatalf("put v%d: %v", seq, err)
		}
	}

	// Put v1, v2, v3 into pendingExact, then cancel v3 so pendingByQueue[1][ok] is cleared.
	putVer(1, grp1)
	putVer(2, 0)
	putVer(3, grp3)
	if err := th.store.FlushAndSeal(ctx); err != nil {
		t.Fatalf("flush and seal: %v", err)
	}
	if err := th.store.CancelGroup(ctx, 0, makeTestGroupID(grp3), 3); err != nil {
		t.Fatalf("cancel v3: %v", err)
	}
	th.store.metaMu.Lock()
	curByQ := th.store.pendingByQueue[qID][orderKey{queueID: qID, atMS: atMS, itemKey: itemKey}]
	pendLen := len(th.store.pendingExact)
	th.store.metaMu.Unlock()
	if pendLen != 2 || curByQ == nil || curByQ.EnqueueSeq != 2 {
		t.Fatalf("precondition mismatch: pendingExact=%d pendingByQueue=%+v, want 2 and EnqueueSeq=2", pendLen, curByQ)
	}

	// During Flush, cancel lower v1 while higher v2 stays live.
	failBackend.before = func() {
		if err := th.store.CancelGroup(ctx, 0, makeTestGroupID(grp1), 1); err != nil {
			t.Fatalf("cancel v1: %v", err)
		}
	}
	if _, err := th.store.FlushPendingSST(ctx); err != nil {
		t.Fatalf("FlushPendingSST: %v", err)
	}

	scanned, err := th.store.ScanDueOrder(ctx, qID, atMS+1, 10)
	if err != nil {
		t.Fatalf("ScanDueOrder: %v", err)
	}
	if len(scanned) != 1 || scanned[0].EnqueueSeq != 2 {
		t.Fatalf("ScanDueOrder=%+v, want single live item with EnqueueSeq=2", scanned)
	}
	var eBuf [EligibilityKeyLen]byte
	rawE, okE, err := th.store.index.Get(EncodeEligibilityKey(&eBuf, atMS, qID))
	if err != nil || !okE {
		t.Fatalf("expected 0x7A eligibility row for live v2: ok=%v err=%v", okE, err)
	}
	cnt, _, _, err := DecodeEligibilityVal(rawE)
	if err != nil || cnt != 1 {
		t.Fatalf("eligibility cnt=%d err=%v, want 1", cnt, err)
	}
}

// TestGCDeferFlushPinsPostProofApplySeqOnConcurrentDelete verifies P1-1 and
// P1-5:
//  1. When a concurrent Pebble delete lands between Step 2 (verifyApplySeq)
//     and proveDeadSegments under DeferFlush: true, pendingDeferredRecycles
//     records minApplySeq >= postProofApplySeq so finalizeDeferredRecycles
//     never unlinks segID before that delete is durably flushed.
//  2. Under DeferFlush: true, RunMaintenanceGC does not prune 0x7C group or
//     bulk cancel markers while flushedApplySeq < applySeq (NeedsFlush=true),
//     and prunes them cleanly once FlushIndex completes.
func TestGCDeferFlushPinsPostProofApplySeqOnConcurrentDelete(t *testing.T) {
	ctx := context.Background()

	t.Run("DeferFlushMinApplySeqCoversConcurrentDeleteBeforeProof", func(t *testing.T) {
		h := newAccountingHarness(t)
		h.put(1, 0)
		h.flush()
		h.seal()
		// Corrupt manifest LiveCount to 0 so seg 1 enters verifiedZero in Step 2
		// while item 1 is still live in Pebble.
		h.loseCount(1)

		var concurrentDeleteApplySeq uint64
		h.store.beforeGCProveDeadHook = func() {
			h.store.beforeGCProveDeadHook = nil
			// Simulate a concurrent Pebble delete landing strictly AFTER
			// verifyApplySeq was sampled in Step 2 and BEFORE proveDeadSegments.
			h.del(1)
			concurrentDeleteApplySeq = h.store.applySeq.Load()
		}

		st, err := h.store.RunMaintenanceGC(ctx, MaintenanceGCConfig{DeferFlush: true})
		h.must(err)
		if !st.NeedsFlush {
			t.Fatalf("expected NeedsFlush=true under DeferFlush")
		}
		if concurrentDeleteApplySeq == 0 {
			t.Fatalf("expected beforeGCProveDeadHook to fire")
		}

		h.store.metaMu.Lock()
		dr, ok := h.store.pendingDeferredRecycles[1]
		h.store.metaMu.Unlock()
		if !ok {
			t.Fatalf("expected seg 1 queued in pendingDeferredRecycles")
		}
		if dr.minApplySeq < concurrentDeleteApplySeq {
			t.Fatalf("P1-1 TOCTOU: deferred recycle minApplySeq=%d < concurrentDeleteApplySeq=%d",
				dr.minApplySeq, concurrentDeleteApplySeq)
		}

		// Calling RunMaintenanceGC(DeferFlush: true) again BEFORE FlushIndex
		// must NOT unlink seg 1 because flushedApplySeq < dr.minApplySeq.
		st2, err := h.store.RunMaintenanceGC(ctx, MaintenanceGCConfig{DeferFlush: true})
		h.must(err)
		if st2.RecycledSegments != 0 || !st2.NeedsFlush {
			t.Fatalf("expected seg 1 to stay deferred before FlushIndex, got %+v", st2)
		}
		if _, exists := h.clog.SegmentInfo(1); !exists {
			t.Fatalf("seg 1 unlinked before concurrent delete flushed!")
		}

		// Once Pebble flushes past concurrentDeleteApplySeq, DeferFlush GC unlinks seg 1.
		h.must(h.store.FlushIndex(ctx))
		st3, err := h.store.RunMaintenanceGC(ctx, MaintenanceGCConfig{DeferFlush: true})
		h.must(err)
		if st3.RecycledSegments != 1 {
			t.Fatalf("expected seg 1 recycled after FlushIndex, got %+v", st3)
		}
		h.requireDrained()
	})

	t.Run("DeferFlushDefersScopeCancelPruneUntilDeletesFlushed", func(t *testing.T) {
		h := newAccountingHarness(t)
		h.put(1, accountingGroup)
		h.flush()
		h.seal()
		h.must(h.store.BulkCancel(ctx, 1, 1))
		h.must(h.store.FlushIndex(ctx))

		// Delete the 0x7B row WITHOUT flushing Pebble (simulating an unflushed
		// sweep delete in memtable when DeferFlush: true runs).
		h.del(1)
		if h.store.flushedApplySeq.Load() >= h.store.applySeq.Load() {
			t.Fatalf("expected unflushed delete (flushed=%d apply=%d)",
				h.store.flushedApplySeq.Load(), h.store.applySeq.Load())
		}

		st1, err := h.store.RunMaintenanceGC(ctx, MaintenanceGCConfig{DeferFlush: true})
		h.must(err)
		if !st1.NeedsFlush {
			t.Fatalf("expected NeedsFlush=true while 0x7B delete is unflushed")
		}
		if st1.PrunedGroupCancels != 0 || st1.PrunedBulkCancels != 0 {
			t.Fatalf("P1-5: 0x7C cancels pruned before 0x7B delete flushed: %+v", st1)
		}

		// After FlushIndex makes the 0x7B delete durable, DeferFlush GC prunes the 0x7C bulk cancel.
		h.must(h.store.FlushIndex(ctx))
		st2, err := h.store.RunMaintenanceGC(ctx, MaintenanceGCConfig{DeferFlush: true})
		h.must(err)
		if st2.PrunedBulkCancels != 1 {
			t.Fatalf("expected 0x7C bulk cancel pruned after FlushIndex, got %+v", st2)
		}
		h.requireDrained()
	})
}

type countingProofIndexBackend struct {
	IndexBackend
	getCalls  atomic.Int64
	iterCalls atomic.Int64
}

func (b *countingProofIndexBackend) Get(logicalKey []byte) ([]byte, bool, error) {
	b.getCalls.Add(1)
	return b.IndexBackend.Get(logicalKey)
}

func (b *countingProofIndexBackend) NewIter(lowerLogical, upperLogical []byte) (IndexIter, error) {
	b.iterCalls.Add(1)
	return b.IndexBackend.NewIter(lowerLogical, upperLogical)
}

func (b *countingProofIndexBackend) reset() {
	b.getCalls.Store(0)
	b.iterCalls.Store(0)
}

// TestGCProveDeadSegmentsReadsOnlyMetaIndexBlock verifies that dead-segment
// verification on sealed v2 segments reads ONLY the compact Meta Index Block
// (not the full payload body) and budgets proveDeadSegments by the actual
// page-aligned Meta Index Block bytes read.
func TestGCProveDeadSegmentsReadsOnlyMetaIndexBlock(t *testing.T) {
	ctx := context.Background()
	th := newTestHarness(t, true, 1<<20, coldlog.ReadBufferPoolConfig{MaxNodeBytes: 8 << 20}, func(c *Config) {
		c.DeferAutoSSTFlush = true
		c.HeavyPointerThresholdBytes = 16 << 20
	})
	defer th.close()

	// Create 4 large dead v2 segments: 64 * 4 KiB payloads per segment (> 256 KiB FileSize),
	// while each segment's Meta Index Block fits in a single 4 KiB page (64*(28+32) = 3840 B).
	const (
		numSegs      = 4
		itemsPerSeg  = 64
		payloadBytes = coldlog.PageSize
		totalItems   = numSegs * itemsPerSeg
	)
	var nextID uint64 = 1
	var segIDs []uint64
	for s := 0; s < numSegs; s++ {
		for i := 0; i < itemsPerSeg; i++ {
			id := nextID
			nextID++
			if _, err := th.store.PutDirectCold(ctx, SpillEntry{
				QueueID:    1,
				AtMS:       5000,
				ItemKey:    makeTestItemKey(id),
				EnqueueSeq: id,
				WALSeq:     id,
				Payload:    makePayload(id, payloadBytes),
			}); err != nil {
				t.Fatalf("PutDirectCold(%d): %v", id, err)
			}
		}
		if _, err := th.store.FlushPendingSST(ctx); err != nil {
			t.Fatalf("FlushPendingSST(seg %d): %v", s, err)
		}
		if err := th.store.FlushAndSeal(ctx); err != nil {
			t.Fatalf("FlushAndSeal(seg %d): %v", s, err)
		}
	}
	for id := uint64(1); id <= totalItems; id++ {
		if err := th.store.DeleteItem(ctx, 1, 5000, makeTestItemKey(id), id); err != nil {
			t.Fatalf("DeleteItem(%d): %v", id, err)
		}
	}

	segs := th.clog.ListSegments()
	if len(segs) != numSegs {
		t.Fatalf("got %d sealed segments, want %d", len(segs), numSegs)
	}
	var totalFileBytes, totalMetaReadBytes uint64
	for _, info := range segs {
		if !info.Sealed || info.MetaIndexLen == 0 {
			t.Fatalf("expected sealed v2 segment with MetaIndexLen > 0, got %+v", info)
		}
		if info.FileSize < itemsPerSeg*coldlog.PageSize {
			t.Fatalf("seg %d FileSize=%d, want >= %d", info.SegmentID, info.FileSize, itemsPerSeg*coldlog.PageSize)
		}
		wantRead := proveSegmentReadBytes(info)
		if wantRead != coldlog.PageSize {
			t.Fatalf("seg %d proveSegmentReadBytes=%d, want %d (MetaIndexLen=%d)",
				info.SegmentID, wantRead, coldlog.PageSize, info.MetaIndexLen)
		}
		segIDs = append(segIDs, info.SegmentID)
		totalFileBytes += info.FileSize
		totalMetaReadBytes += wantRead
	}

	// 1. Single segment proof reads ONLY 1 page (4 KiB), NOT the 256+ KiB payload body.
	beforeRead := th.fs.Stats().BytesRead
	dead1, err := th.store.proveDeadSegments(ctx, []uint64{segIDs[0]}, coldlog.PageSize)
	if err != nil {
		t.Fatalf("proveDeadSegments(single): %v", err)
	}
	if len(dead1) != 1 || dead1[0] != segIDs[0] {
		t.Fatalf("proveDeadSegments(single) = %v, want [%d]", dead1, segIDs[0])
	}
	deltaSingle := uint64(th.fs.Stats().BytesRead - beforeRead)
	if deltaSingle != coldlog.PageSize {
		t.Fatalf("single dead-segment proof read %d bytes, want %d (FileSize=%d)",
			deltaSingle, coldlog.PageSize, segs[0].FileSize)
	}
	if deltaSingle*32 >= segs[0].FileSize {
		t.Fatalf("expected read bytes (%d) << FileSize (%d)", deltaSingle, segs[0].FileSize)
	}

	// 2. All 4 segments fit under a 16 KiB budget (far below a single segment's 256+ KiB FileSize).
	if totalMetaReadBytes >= segs[0].FileSize {
		t.Fatalf("expected totalMetaReadBytes (%d) < single FileSize (%d)", totalMetaReadBytes, segs[0].FileSize)
	}
	beforeAll := th.fs.Stats().BytesRead
	deadAll, err := th.store.proveDeadSegments(ctx, segIDs, totalMetaReadBytes)
	if err != nil {
		t.Fatalf("proveDeadSegments(all): %v", err)
	}
	if len(deadAll) != numSegs {
		t.Fatalf("proveDeadSegments(all) proved %v, want all %d segments under %d-byte budget",
			deadAll, numSegs, totalMetaReadBytes)
	}
	deltaAll := uint64(th.fs.Stats().BytesRead - beforeAll)
	if deltaAll != totalMetaReadBytes {
		t.Fatalf("4-segment proof read %d bytes, want %d (total FileSize=%d)",
			deltaAll, totalMetaReadBytes, totalFileBytes)
	}
}

// TestProveSegmentDeadIterPathCatchesAllRefSources verifies that proveSegmentDead's
// >= 8 keys sorted forward IndexIter path catches live references across Pebble
// 0x7B, pendingExact, flushingExact, activeCut.rewrites, and inFlightCut.rewrites,
// repairs manifests identically to the < 8 point-Get path, and refuses deletion.
func TestProveSegmentDeadIterPathCatchesAllRefSources(t *testing.T) {
	ctx := context.Background()
	const items = 16

	newCountingHarness := func(t *testing.T) (*accountingHarness, *countingProofIndexBackend) {
		t.Helper()
		h := newAccountingHarness(t)
		cnt := &countingProofIndexBackend{IndexBackend: h.store.index}
		h.store.index = cnt
		return h, cnt
	}

	assertParityWithPointGet := func(t *testing.T, s *Store, segID uint64, keys []exactKey) {
		t.Helper()
		batchRefs := make(map[coldlog.PayloadRef]ColdItem)
		if err := s.collectSegmentReferencesBatch(append([]exactKey(nil), keys...), segID, batchRefs); err != nil {
			t.Fatalf("collectSegmentReferencesBatch: %v", err)
		}
		pointRefs := make(map[coldlog.PayloadRef]ColdItem)
		for _, ek := range keys {
			if err := s.collectSegmentReferences(ek, segID, pointRefs); err != nil {
				t.Fatalf("collectSegmentReferences(%+v): %v", ek, err)
			}
		}
		if len(batchRefs) != len(pointRefs) {
			t.Fatalf("ref count mismatch: batch=%d point=%d", len(batchRefs), len(pointRefs))
		}
		for ref, want := range pointRefs {
			got, ok := batchRefs[ref]
			if !ok || got != want {
				t.Fatalf("ref %+v mismatch: got=(%v, %+v) want=%+v", ref, ok, got, want)
			}
		}
	}

	t.Run("pebble_0x7B", func(t *testing.T) {
		h, cnt := newCountingHarness(t)
		var keys []exactKey
		for id := uint64(1); id <= items; id++ {
			h.put(id, 0)
			keys = append(keys, exactKey{queueID: 1, itemKey: makeTestItemKey(id), enqueueSeq: id})
		}
		h.flush()
		h.seal()
		if ids := h.segments(); fmt.Sprint(ids) != "[1]" {
			t.Fatalf("expected all %d items on seg 1, got %v", items, ids)
		}
		// Keep 3 non-adjacent items live (2, 9, 15) and delete the rest.
		live := map[uint64]bool{2: true, 9: true, 15: true}
		for id := uint64(1); id <= items; id++ {
			if !live[id] {
				h.del(id)
			}
		}
		assertParityWithPointGet(t, h.store, 1, keys)

		h.loseCount(1)
		cnt.reset()
		dead, err := h.store.proveSegmentFileDead(ctx, 1)
		h.must(err)
		if dead {
			t.Fatal("proveSegmentFileDead marked segment with live 0x7B rows dead")
		}
		if cnt.iterCalls.Load() != 1 || cnt.getCalls.Load() != 0 {
			t.Fatalf("expected 1 NewIter and 0 Get on >=8 keys path, got iter=%d get=%d",
				cnt.iterCalls.Load(), cnt.getCalls.Load())
		}
		h.requireMismatches(1)
		h.requireExact("after pebble 0x7B repair")
		if m, ok := h.store.SegmentManifest(1); !ok || m.LiveCount != 3 {
			t.Fatalf("repaired manifest = (%v, %+v), want LiveCount=3", ok, m)
		}
		for id := range live {
			h.requireReadable(id)
			h.del(id)
		}
		h.requireDrained()
	})

	t.Run("all_dead_iter_proves_dead", func(t *testing.T) {
		h, cnt := newCountingHarness(t)
		for id := uint64(1); id <= items; id++ {
			h.put(id, 0)
		}
		h.flush()
		h.seal()
		if ids := h.segments(); fmt.Sprint(ids) != "[1]" {
			t.Fatalf("expected all %d items on seg 1, got %v", items, ids)
		}
		for id := uint64(1); id <= items; id++ {
			h.del(id)
		}
		cnt.reset()
		dead, err := h.store.proveSegmentFileDead(ctx, 1)
		h.must(err)
		if !dead {
			t.Fatal("expected segment 1 proven dead once all 16 items deleted")
		}
		if cnt.iterCalls.Load() != 1 || cnt.getCalls.Load() != 0 {
			t.Fatalf("all-dead proof: expected 1 NewIter and 0 Get, got iter=%d get=%d",
				cnt.iterCalls.Load(), cnt.getCalls.Load())
		}
		h.requireDrained()
	})

	t.Run("pendingExact", func(t *testing.T) {
		h, cnt := newCountingHarness(t)
		var keys []exactKey
		for id := uint64(1); id <= items; id++ {
			h.put(id, 0)
			keys = append(keys, exactKey{queueID: 1, itemKey: makeTestItemKey(id), enqueueSeq: id})
		}
		h.seal()
		assertParityWithPointGet(t, h.store, 1, keys)

		h.loseCount(1)
		cnt.reset()
		dead, err := h.store.proveSegmentFileDead(ctx, 1)
		h.must(err)
		if dead {
			t.Fatal("proveSegmentFileDead missed pendingExact refs on >=8 keys path")
		}
		if cnt.iterCalls.Load() != 1 || cnt.getCalls.Load() != 0 {
			t.Fatalf("expected 1 NewIter and 0 Get, got iter=%d get=%d", cnt.iterCalls.Load(), cnt.getCalls.Load())
		}
		h.requireMismatches(1)
		h.requireExact("after pendingExact repair")
		if m, ok := h.store.SegmentManifest(1); !ok || m.LiveCount != items {
			t.Fatalf("repaired manifest = (%v, %+v), want LiveCount=%d", ok, m, items)
		}
		for id := uint64(1); id <= items; id++ {
			h.requireReadable(id)
			h.del(id)
		}
		h.requireDrained()
	})

	t.Run("flushingExact", func(t *testing.T) {
		h, cnt := newCountingHarness(t)
		var keys []exactKey
		for id := uint64(1); id <= items; id++ {
			h.put(id, 0)
			keys = append(keys, exactKey{queueID: 1, itemKey: makeTestItemKey(id), enqueueSeq: id})
		}
		h.seal()
		h.hook.before = func() {
			assertParityWithPointGet(t, h.store, 1, keys)
			h.loseCount(1)
			cnt.reset()
			dead, err := h.store.proveSegmentFileDead(ctx, 1)
			h.must(err)
			if dead {
				t.Error("proveSegmentFileDead missed flushingExact refs on >=8 keys path")
			}
			if cnt.iterCalls.Load() != 1 || cnt.getCalls.Load() != 0 {
				t.Errorf("expected 1 NewIter and 0 Get, got iter=%d get=%d", cnt.iterCalls.Load(), cnt.getCalls.Load())
			}
			h.requireExact("after flushingExact repair")
		}
		h.flush()
		h.requireMismatches(1)
		for id := uint64(1); id <= items; id++ {
			h.requireReadable(id)
			h.del(id)
		}
		h.requireDrained()
	})

	for _, inFlight := range []bool{false, true} {
		name := "activeCut_rewrites"
		if inFlight {
			name = "inFlightCut_rewrites"
		}
		t.Run(name, func(t *testing.T) {
			h, cnt := newCountingHarness(t)
			var keys []exactKey
			for id := uint64(1); id <= items; id++ {
				h.put(id, 0)
				keys = append(keys, exactKey{queueID: 1, itemKey: makeTestItemKey(id), enqueueSeq: id})
			}
			h.flush()
			h.seal()

			h.store.EnableSingleCut(100)
			for id := uint64(1); id <= items; id++ {
				_, err := h.store.PutDirectCold(ctx, SpillEntry{
					QueueID:    1,
					AtMS:       6000,
					ItemKey:    makeTestItemKey(id),
					EnqueueSeq: id,
					MutSeq:     100 + id,
					WALSeq:     100 + id,
					Payload:    makePayload(1000+id, 700),
				})
				h.must(err)
			}
			h.seal()

			var cut CheckpointCut
			if inFlight {
				var err error
				cut, err = h.store.BeginCheckpointCut(100 + items)
				h.must(err)
			}
			assertParityWithPointGet(t, h.store, 2, keys)

			h.loseCount(2)
			h.store.metaMu.Lock()
			if h.store.activeCut != nil {
				delete(h.store.activeCut.segRefs, 2)
			}
			if h.store.inFlightCut != nil {
				delete(h.store.inFlightCut.segRefs, 2)
			}
			h.store.metaMu.Unlock()

			cnt.reset()
			dead, err := h.store.proveSegmentFileDead(ctx, 2)
			h.must(err)
			if dead {
				t.Fatalf("proveSegmentFileDead missed %s refs on >=8 keys path", name)
			}
			if cnt.iterCalls.Load() != 1 || cnt.getCalls.Load() != 0 {
				t.Fatalf("expected 1 NewIter and 0 Get, got iter=%d get=%d", cnt.iterCalls.Load(), cnt.getCalls.Load())
			}
			h.requireMismatches(1)
			if m, ok := h.store.SegmentManifest(2); !ok || m.LiveCount != items {
				t.Fatalf("seg 2 manifest after repair: ok=%v m=%+v, want LiveCount=%d", ok, m, items)
			}

			if !inFlight {
				cut, err = h.store.BeginCheckpointCut(100 + items)
				h.must(err)
			}
			h.must(h.store.CommitCheckpointCut(ctx, cut))
			for id := uint64(1); id <= items; id++ {
				h.del(id)
			}
			cut2, err := h.store.BeginCheckpointCut(200)
			h.must(err)
			h.must(h.store.CommitCheckpointCut(ctx, cut2))
			h.gc(4)
			if ids := h.segments(); len(ids) != 0 {
				t.Fatalf("segments %v remained after drain", ids)
			}
		})
	}

	t.Run("both_pebble_and_overlay_same_segment", func(t *testing.T) {
		h, cnt := newCountingHarness(t)
		var keys []exactKey
		for id := uint64(1); id <= items; id++ {
			h.put(id, 0)
			keys = append(keys, exactKey{queueID: 1, itemKey: makeTestItemKey(id), enqueueSeq: id})
		}
		h.flush()
		// Keep seg 1 open so Single-Cut rewrites land at distinct offsets in the same seg 1.
		h.store.EnableSingleCut(100)
		const rewrites = 4
		for id := uint64(1); id <= rewrites; id++ {
			_, err := h.store.PutDirectCold(ctx, SpillEntry{
				QueueID:    1,
				AtMS:       6000,
				ItemKey:    makeTestItemKey(id),
				EnqueueSeq: id,
				MutSeq:     100 + id,
				WALSeq:     100 + id,
				Payload:    makePayload(2000+id, 700),
			})
			h.must(err)
		}
		h.seal()
		if ids := h.segments(); fmt.Sprint(ids) != "[1]" {
			t.Fatalf("expected all pre-cut and rewritten copies on seg 1, got %v", ids)
		}
		assertParityWithPointGet(t, h.store, 1, keys)

		h.loseCount(1)
		h.store.metaMu.Lock()
		delete(h.store.activeCut.segRefs, 1)
		h.store.metaMu.Unlock()

		cnt.reset()
		dead, err := h.store.proveSegmentFileDead(ctx, 1)
		h.must(err)
		if dead {
			t.Fatal("proveSegmentFileDead marked seg 1 dead")
		}
		if cnt.iterCalls.Load() != 1 || cnt.getCalls.Load() != 0 {
			t.Fatalf("expected 1 NewIter and 0 Get, got iter=%d get=%d", cnt.iterCalls.Load(), cnt.getCalls.Load())
		}
		h.requireMismatches(1)
		// Must count all 16 pre-cut Pebble 0x7B refs + 4 distinct overlay rewrite refs = 20.
		if m, ok := h.store.SegmentManifest(1); !ok || m.LiveCount != items+rewrites {
			t.Fatalf("seg 1 manifest after repair: ok=%v m=%+v, want LiveCount=%d", ok, m, items+rewrites)
		}
		cut, err := h.store.BeginCheckpointCut(100 + rewrites)
		h.must(err)
		h.must(h.store.CommitCheckpointCut(ctx, cut))
		if m, ok := h.store.SegmentManifest(1); !ok || m.LiveCount != items {
			t.Fatalf("seg 1 manifest after CommitCheckpointCut: ok=%v m=%+v, want LiveCount=%d", ok, m, items)
		}
	})

	t.Run("duplicate_itemKey_enqueueSeq_diff_queueID", func(t *testing.T) {
		h, cnt := newCountingHarness(t)
		for id := uint64(1); id <= 10; id++ {
			h.put(id, 0)
		}
		h.flush()
		h.seal()
		for id := uint64(2); id <= 10; id++ {
			h.del(id)
		}
		// Build a 12-key batch containing both (qID=99, key=1, seq=1) and (qID=1, key=1, seq=1).
		keys := make([]exactKey, 0, 12)
		keys = append(keys, exactKey{queueID: 99, itemKey: makeTestItemKey(1), enqueueSeq: 1})
		for id := uint64(10); id >= 1; id-- {
			keys = append(keys, exactKey{queueID: 1, itemKey: makeTestItemKey(id), enqueueSeq: id})
		}
		keys = append(keys, exactKey{queueID: 2, itemKey: makeTestItemKey(1), enqueueSeq: 1})

		cnt.reset()
		batchRefs := make(map[coldlog.PayloadRef]ColdItem)
		h.must(h.store.collectSegmentReferencesBatch(append([]exactKey(nil), keys...), 1, batchRefs))
		if cnt.iterCalls.Load() != 1 || cnt.getCalls.Load() != 0 {
			t.Fatalf("expected 1 NewIter and 0 Get, got iter=%d get=%d", cnt.iterCalls.Load(), cnt.getCalls.Load())
		}
		if len(batchRefs) != 1 {
			t.Fatalf("expected exactly 1 matching ref for qID=1, got %d (%+v)", len(batchRefs), batchRefs)
		}
		for _, it := range batchRefs {
			if it.QueueID != 1 || it.EnqueueSeq != 1 {
				t.Fatalf("unexpected matched item %+v", it)
			}
		}
		assertParityWithPointGet(t, h.store, 1, keys)
	})
}

// TestGCKeepsSegmentWithCorruptMetaIndexBlock verifies that bit rot in either
// the Meta Index Block entries or its trailing zero padding on a dead sealed v2
// segment halts coldlog, refuses deletion, and reports a segment mismatch.
func TestGCKeepsSegmentWithCorruptMetaIndexBlock(t *testing.T) {
	cases := []struct {
		name   string
		offset func(coldlog.SegmentInfo) int64
	}{
		{
			name:   "entry_bytes",
			offset: func(info coldlog.SegmentInfo) int64 { return int64(info.MetaIndexOff) + 4 },
		},
		{
			name:   "trailing_padding",
			offset: func(info coldlog.SegmentInfo) int64 { return int64(info.MetaIndexOff) + int64(info.MetaIndexLen) + 1 },
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			h := newAccountingHarness(t)
			h.put(1, 0)
			h.flush()
			h.seal()
			h.del(1)

			info, ok := h.clog.SegmentInfo(1)
			if !ok || info.MetaIndexLen == 0 || info.MetaIndexLen >= coldlog.PageSize {
				t.Fatalf("expected v2 segment with 0 < MetaIndexLen < PageSize, got %+v", info)
			}
			h.fs.InjectBitRot("seg-000001.dat", tc.offset(info), 0x04)

			_, err := h.store.RunMaintenanceGC(context.Background(), MaintenanceGCConfig{})
			if !errors.Is(err, coldlog.ErrColdHalted) {
				t.Fatalf("RunMaintenanceGC error = %v, want %v", err, coldlog.ErrColdHalted)
			}
			if ids := h.segments(); fmt.Sprint(ids) != "[1]" {
				t.Fatalf("corrupt segment was not kept on disk: segments=%v", ids)
			}
			h.requireMismatches(1)
		})
	}
}
