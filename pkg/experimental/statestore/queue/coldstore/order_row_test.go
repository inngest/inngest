package coldstore

import (
	"context"
	"fmt"
	"math"
	"testing"
)

// putSeq writes a version of item 1 in queue 1.  each version has the same ID
// and the same due time, so all versions share one order key.  a buffered
// version stays in the spill pool.
func (h *accountingHarness) putSeq(seq uint64, buffered bool) {
	h.t.Helper()
	e := SpillEntry{
		QueueID:    1,
		AtMS:       5000,
		ItemKey:    makeTestItemKey(1),
		EnqueueSeq: seq,
		WALSeq:     seq,
		GroupID:    makeTestGroupID(accountingGroup),
		Payload:    makePayload(seq, 700),
	}
	var err error
	if buffered {
		err = h.store.Spill(context.Background(), e)
	} else {
		_, err = h.store.PutDirectCold(context.Background(), e)
	}
	h.must(err)
}

func (h *accountingHarness) delSeq(seq uint64) {
	h.t.Helper()
	h.must(h.store.DeleteItem(context.Background(), 1, 5000, makeTestItemKey(1), seq))
}

// requireOrderRows requires that each order row belongs to an exact row with
// the same payload, that each eligibility count is the number of order rows,
// and that a scan returns only the live versions.
func (h *accountingHarness) requireOrderRows(where string, live ...uint64) {
	h.t.Helper()
	orders := make(map[eligKey]uint32)
	low, up := familyBounds(FamilyOrder)
	h.must(h.store.scanRange(low, up, func(k, v []byte) error {
		qID, atMS, itemKey, err := DecodeOrderKey(k)
		if err != nil {
			return err
		}
		ov, err := DecodeOrderVal(v)
		if err != nil {
			return err
		}
		orders[eligKey{atMS: atMS, queueID: qID}]++
		var xBuf [ExactItemKeyLen]byte
		raw, ok, err := h.store.index.Get(EncodeExactItemKey(&xBuf, itemKey, ov.EnqueueSeq))
		if err != nil {
			return err
		}
		if !ok {
			h.t.Errorf("%s: the order row of seq %d has no exact row", where, ov.EnqueueSeq)
			return nil
		}
		ev, err := DecodeExactItemVal(raw)
		if err != nil {
			return err
		}
		if ev.Ref != ov.Ref {
			h.t.Errorf("%s: the order row of seq %d has payload %+v, want %+v", where, ov.EnqueueSeq, ov.Ref, ev.Ref)
		}
		return nil
	}))
	low, up = familyBounds(FamilyEligibility)
	h.must(h.store.scanRange(low, up, func(k, v []byte) error {
		atMS, qID, err := DecodeEligibilityKey(k)
		if err != nil {
			return err
		}
		count, _, _, err := DecodeEligibilityVal(v)
		if err != nil {
			return err
		}
		el := eligKey{atMS: atMS, queueID: qID}
		if count != orders[el] {
			h.t.Errorf("%s: eligibility count %d, want %d", where, count, orders[el])
		}
		delete(orders, el)
		return nil
	}))
	if len(orders) != 0 {
		h.t.Errorf("%s: order rows without an eligibility row %v", where, orders)
	}
	items, err := h.store.ScanDueOrder(context.Background(), 1, math.MaxInt64, 100)
	h.must(err)
	var got []uint64
	for _, it := range items {
		got = append(got, it.EnqueueSeq)
	}
	if fmt.Sprint(got) != fmt.Sprint(live) {
		h.t.Errorf("%s: scan returned %v, want %v", where, got, live)
	}
}

func TestOrderRowOfReplacedItem(t *testing.T) {
	ctx := context.Background()
	for _, bulk := range []bool{false, true} {
		cancel := func(h *accountingHarness, seq uint64) {
			if bulk {
				h.must(h.store.BulkCancel(ctx, 1, seq))
				return
			}
			h.must(h.store.CancelGroup(ctx, 0, makeTestGroupID(accountingGroup), seq))
		}
		removeOld := map[string]func(h *accountingHarness){
			"sweep": func(h *accountingHarness) {
				_, err := h.store.RelocateSegment(ctx, 1)
				h.must(err)
			},
			"delete": func(h *accountingHarness) { h.delSeq(1) },
		}
		endNew := map[string]func(h *accountingHarness){
			"cancel": func(h *accountingHarness) { cancel(h, 2) },
			"delete": func(h *accountingHarness) { h.delSeq(2) },
			"live":   func(h *accountingHarness) {},
		}
		for removeName, remove := range removeOld {
			for endName, end := range endNew {
				for _, state := range []string{"buffered", "pending", "build", "cancel in build", "ingested"} {
					for _, reopen := range []bool{false, true} {
						t.Run(fmt.Sprintf("bulk=%v/%s/%s/%s/reopen=%v", bulk, removeName, endName, state, reopen), func(t *testing.T) {
							h := newAccountingHarness(t)
							h.putSeq(1, false)
							h.flush()
							h.seal()
							cancel(h, 1)
							h.putSeq(2, state == "buffered")
							switch state {
							case "buffered", "pending":
								remove(h)
								end(h)
							case "build":
								h.hook.before = func() {
									remove(h)
									end(h)
								}
							case "cancel in build":
								remove(h)
								h.hook.before = func() { end(h) }
							case "ingested":
								remove(h)
								h.hook.after = func(err error) error {
									end(h)
									return err
								}
							}
							var live []uint64
							if endName == "live" {
								live = []uint64{2}
							}
							h.flush()
							h.requireOrderRows("after flush", live...)
							if reopen {
								h.reopen()
								h.requireOrderRows("after reopen", live...)
							}
							h.gc(6)
							h.requireOrderRows("after gc", live...)
							h.requireExact("after gc")
						})
					}
				}
			}
		}
	}
}
