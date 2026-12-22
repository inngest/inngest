package coldstore

import (
	"context"
	"errors"
	"fmt"
	"testing"

	"github.com/inngest/inngest/pkg/experimental/statestore/coldlog"
	"github.com/inngest/inngest/pkg/experimental/statestore/queue"
)

var (
	errIngestFlush = errors.New("flush failed")
	errIngestRead  = errors.New("read failed")
)

// failGetBackend fails the next Get after armed is set.
type failGetBackend struct {
	IndexBackend
	armed bool
}

func (b *failGetBackend) Get(key []byte) ([]byte, bool, error) {
	if b.armed {
		b.armed = false
		return nil, false, errIngestRead
	}
	return b.IndexBackend.Get(key)
}

// failIngest flushes the pending items with an ingest that fails.  committed
// selects whether the rows are in the index at that time.  race runs after the
// ingest returned and before the store reads the result.
func (h *accountingHarness) failIngest(committed bool, race func()) {
	h.t.Helper()
	ctx, stop := context.WithCancel(context.Background())
	defer stop()
	want := errIngestFlush
	if !committed {
		want = context.Canceled
		h.hook.started = stop
	}
	h.hook.after = func(err error) error {
		if committed {
			h.must(err)
		}
		race()
		return want
	}
	_, err := h.store.FlushPendingSST(ctx)
	if committed {
		h.must(err)
	} else if !errors.Is(err, want) {
		h.t.Fatalf("flush error %v, want %v", err, want)
	}
}

// requireDBCounts compares the row counts per queue and group with the index.
func (h *accountingHarness) requireDBCounts(where string) {
	h.t.Helper()
	queues := map[uint64]int64{}
	groups := map[uint64]int64{}
	low, up := familyBounds(FamilyExactItem)
	h.must(h.store.scanRange(low, up, func(k, v []byte) error {
		qID, _, _, err := DecodeExactItemKey(k)
		if err != nil {
			return err
		}
		ev, err := DecodeExactItemVal(v)
		if err != nil {
			return err
		}
		queues[qID]++
		if ev.GroupIDHash != 0 && ev.Flags&queue.ItemFlagFinalize == 0 {
			groups[ev.GroupIDHash]++
		}
		return nil
	}))
	h.store.metaMu.Lock()
	defer h.store.metaMu.Unlock()
	if got, want := fmt.Sprint(h.store.dbQueueCount), fmt.Sprint(queues); got != want {
		h.t.Errorf("%s: queue row counts %s, want %s", where, got, want)
	}
	if got, want := fmt.Sprint(h.store.dbGroupCount), fmt.Sprint(groups); got != want {
		h.t.Errorf("%s: group row counts %s, want %s", where, got, want)
	}
}

// a delete or a cancel runs between the ingest filter and the end of a failed
// ingest.  the counts must match the rows, whether the ingest committed or not.
func TestFailedIngestRacesWithRemoval(t *testing.T) {
	ctx := context.Background()
	const items = 6
	races := map[string]func(h *accountingHarness){
		"none":   func(*accountingHarness) {},
		"delete": func(h *accountingHarness) { h.del(1) },
		"delete all": func(h *accountingHarness) {
			for id := uint64(1); id <= items; id++ {
				h.del(id)
			}
		},
		"group cancel": func(h *accountingHarness) { h.must(h.store.CancelGroup(ctx, 0, accountingGroup, items)) },
		"bulk cancel":  func(h *accountingHarness) { h.must(h.store.BulkCancel(ctx, 1, items)) },
		// the cancel record exists, and the maps still contain the items.
		"cancel before prune": func(h *accountingHarness) {
			h.store.metaMu.Lock()
			defer h.store.metaMu.Unlock()
			h.store.groupCancels[accountingGroup] = items
		},
		"delete and put again": func(h *accountingHarness) {
			h.del(1)
			h.put(1, accountingGroup)
		},
		"put again": func(h *accountingHarness) { h.put(1, accountingGroup) },
	}
	for name, race := range races {
		for _, committed := range []bool{false, true} {
			for _, rewrite := range []bool{false, true} {
				t.Run(fmt.Sprintf("%s/committed=%v/rewrite=%v", name, committed, rewrite), func(t *testing.T) {
					h := newAccountingHarness(t)
					h.put(items+1, 0)
					for id := uint64(1); id <= items; id++ {
						if rewrite || id%2 == 0 {
							h.put(id, accountingGroup)
						}
					}
					if rewrite {
						// the index already contains a row for each item.
						h.flush()
						h.seal()
						for id := uint64(1); id <= items; id++ {
							h.put(id, accountingGroup)
						}
					} else {
						for id := uint64(1); id <= items; id += 2 {
							h.put(id, accountingGroup)
						}
					}
					h.failIngest(committed, func() { race(h) })
					if name == "cancel before prune" {
						h.store.metaMu.Lock()
						h.store.pruneCanceledMetaLocked(0, accountingGroup, items, false)
						h.store.metaMu.Unlock()
					}
					h.requireExact("after the failed ingest")
					h.requireDBCounts("after the failed ingest")
					var want []uint64
					switch name {
					case "none", "delete and put again", "put again":
						want = []uint64{1, 2, 3, 4, 5, 6, 7}
					case "delete":
						want = []uint64{2, 3, 4, 5, 6, 7}
					case "bulk cancel", "group cancel", "cancel before prune", "delete all":
						want = []uint64{7}
					}
					found := func() (ids []uint64) {
						for id := uint64(1); id <= items+1; id++ {
							_, ok, err := h.store.LookupExactItem(ctx, 1, makeTestItemKey(id), id)
							h.must(err)
							if ok {
								ids = append(ids, id)
							}
						}
						return ids
					}
					if got := found(); fmt.Sprint(got) != fmt.Sprint(want) {
						t.Fatalf("items %v, want %v", got, want)
					}
					h.flush()
					h.requireDBCounts("after the next flush")
					for _, id := range want {
						h.requireReadable(id)
					}
					if got := found(); fmt.Sprint(got) != fmt.Sprint(want) {
						t.Fatalf("items after gc %v, want %v", got, want)
					}
					for _, id := range want {
						h.del(id)
					}
					h.requireDrained()
					h.requireDBCounts("after drain")
				})
			}
		}
	}
}

// the result of an ingest must not depend on a later read of the index.
func TestReadErrorAfterIngestCommitKeepsItems(t *testing.T) {
	h := newAccountingHarness(t)
	get := &failGetBackend{IndexBackend: h.hook.IndexBackend}
	h.hook.IndexBackend = get
	h.put(1, 0)
	h.seal()
	h.failIngest(true, func() { get.armed = true })
	get.armed = false
	h.requireExact("after the failed flush")

	// this ingest does not commit.  a row of item 1 must not hide that.
	h.put(2, 0)
	h.failIngest(false, func() {})
	h.requireExact("after the failed ingest")
	h.requireReadable(1)
	h.requireReadable(2)
	h.del(1)
	h.del(2)
	h.requireDrained()
}

// a panic during the ingest does not show if the rows are in the index.  no
// segment is unlinked until a reopen reads the rows.
func TestPanicDuringIngestStopsUnlink(t *testing.T) {
	for _, committed := range []bool{false, true} {
		t.Run(fmt.Sprintf("committed=%v", committed), func(t *testing.T) {
			h := newAccountingHarness(t)
			h.put(1, 0)
			h.put(2, 0)
			h.seal()
			boom := func() { panic("boom") }
			if committed {
				h.hook.after = func(error) error {
					boom()
					return nil
				}
			} else {
				h.hook.started = boom
			}
			func() {
				defer func() {
					if recover() == nil {
						t.Fatal("the panic did not reach the caller")
					}
				}()
				_, _ = h.store.FlushPendingSST(context.Background())
			}()
			if err := h.clog.HaltedErr(); !errors.Is(err, coldlog.ErrColdHalted) {
				t.Fatalf("halt error %v, want %v", err, coldlog.ErrColdHalted)
			}
			h.del(1)
			h.del(2)
			_, _ = h.store.RunMaintenanceGC(context.Background(), MaintenanceGCConfig{})
			if n := len(h.clog.ListSegments()); n != 1 {
				t.Fatalf("%d segments, want 1", n)
			}
		})
	}
}
