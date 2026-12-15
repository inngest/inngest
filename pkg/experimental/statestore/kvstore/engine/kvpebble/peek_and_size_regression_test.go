package kvpebble_test

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/inngest/inngest/pkg/experimental/statestore/kvstore"
	kvengine "github.com/inngest/inngest/pkg/experimental/statestore/kvstore/engine"
	"github.com/inngest/inngest/pkg/experimental/statestore/kvstore/engine/kvpebble"
	"github.com/inngest/inngest/pkg/experimental/statestore/sim"
)

type immediateTestLog struct {
	mu   sync.Mutex
	next uint64
}

func (l *immediateTestLog) Stage([]byte) (kvengine.Staged, error) {
	l.mu.Lock()
	l.next++
	lsn := l.next
	l.mu.Unlock()
	return kvengine.Staged{LSN: lsn}, nil
}

func (l *immediateTestLog) Finish(context.Context, kvengine.Staged) error { return nil }
func (l *immediateTestLog) WaitCommitted(context.Context, uint64) error   { return nil }

// countingSnapEngine wraps *kvpebble.Engine to count snapshot acquisitions and
// pause mid-scan so concurrent writers reliably commit & apply during a single
// Peek scan.
type countingSnapEngine struct {
	*kvpebble.Engine
	snapCreated atomic.Int64
	scanCalls   atomic.Int64
	midScanHook func()
}

type hookedListSnap struct {
	kvengine.ListSnapshot
	scanCalls   *atomic.Int64
	midScanHook func()
}

func (s *hookedListSnap) ScanListItems(k kvstore.Key, minSeq, maxSeq uint64, fn func(seq uint64, itemID string, val []byte) bool) error {
	s.scanCalls.Add(1)
	hooked := false
	return s.ListSnapshot.ScanListItems(k, minSeq, maxSeq, func(seq uint64, itemID string, val []byte) bool {
		if !hooked && s.midScanHook != nil {
			hooked = true
			s.midScanHook()
		}
		return fn(seq, itemID, val)
	})
}

func (e *countingSnapEngine) NewListSnapshot(k kvstore.Key) (kvengine.ListSnapshot, error) {
	e.snapCreated.Add(1)
	snap, err := e.Engine.NewListSnapshot(k)
	if err != nil {
		return nil, err
	}
	return &hookedListSnap{
		ListSnapshot: snap,
		scanCalls:    &e.scanCalls,
		midScanHook:  e.midScanHook,
	}, nil
}

// TestPebblePeekZeroRetriesUnderConcurrentWrites verifies Fix [A]: Peek uses an
// immutable Pebble snapshot acquired briefly under st.mu so concurrent Push,
// Remove, Commit, and Apply during a slow Pebble scan NEVER discard and retry
// the scan, and always return a point-in-time consistent snapshot.
func TestPebblePeekZeroRetriesUnderConcurrentWrites(t *testing.T) {
	ctx := context.Background()
	clk := sim.NewSimClock(time.Date(2026, 12, 5, 0, 0, 0, 0, time.UTC))

	peb, err := kvpebble.Open(kvpebble.Options{Dir: t.TempDir()})
	if err != nil {
		t.Fatalf("kvpebble.Open: %v", err)
	}
	defer func() { _ = peb.Close() }()

	log := &immediateTestLog{}
	var midScanCommit func()
	eng := &countingSnapEngine{
		Engine: peb,
		midScanHook: func() {
			if midScanCommit != nil {
				midScanCommit()
			}
		},
	}

	tbl, err := kvengine.NewTable(kvengine.TableOptions{
		Engine: eng,
		Log:    log,
		Clock:  clk,
	})
	if err != nil {
		t.Fatalf("NewTable: %v", err)
	}

	var tenant [32]byte
	tenant[0] = 0x42
	listKey, err := kvstore.NewKey(tenant, kvstore.KindList, "inbox", "busy-list")
	if err != nil {
		t.Fatalf("NewKey: %v", err)
	}

	// Seed 50 items into Pebble so ScanListItems reads real Pebble state.
	for i := 0; i < 50; i++ {
		if _, err := tbl.Push(ctx, kvstore.PushReq{
			Key:  listKey,
			Item: kvstore.Item{ID: fmt.Sprintf("seed-%03d", i), Value: []byte(`{"v":1}`)},
		}); err != nil {
			t.Fatalf("seed Push %d: %v", i, err)
		}
	}
	if err := tbl.Commit(log.next); err != nil {
		t.Fatalf("seed Commit: %v", err)
	}

	// stage one overlay item (committed, not yet applied to Pebble) so Peek takes
	// the overlay + Pebble snapshot merge path.
	if _, err := tbl.Push(ctx, kvstore.PushReq{
		Key:  listKey,
		Item: kvstore.Item{ID: "overlay-1", Value: []byte(`{"v":2}`)},
	}); err != nil {
		t.Fatalf("overlay Push: %v", err)
	}
	tbl.AdvanceCommit(log.next)

	// Deterministic mid-scan write + Apply: while Peek is scanning the Pebble
	// snapshot, push a new item, remove seed-000, and Commit/Apply all of them
	// into Pebble (which previously forced a full scan discard + retry!).
	midScanCommit = func() {
		if _, err := tbl.Push(ctx, kvstore.PushReq{
			Key:  listKey,
			Item: kvstore.Item{ID: "concurrent-after-cut", Value: []byte(`{"v":3}`)},
		}); err != nil {
			t.Errorf("mid-scan Push: %v", err)
			return
		}
		if err := tbl.Remove(ctx, kvstore.RemoveReq{
			Key: listKey,
			IDs: []string{"seed-000"},
		}); err != nil {
			t.Errorf("mid-scan Remove: %v", err)
			return
		}
		if err := tbl.Commit(log.next); err != nil {
			t.Errorf("mid-scan Commit: %v", err)
		}
	}

	items, meta, truncated, err := tbl.PeekRangeBoundedWithMeta(ctx, listKey, 0, 0, kvstore.NoMaxSeq, 0, 0)
	if err != nil {
		t.Fatalf("PeekRangeBoundedWithMeta: %v", err)
	}
	if truncated {
		t.Fatal("expected truncated=false")
	}
	if got := eng.scanCalls.Load(); got != 1 {
		t.Fatalf("Pebble snapshot scan ran %d times, want 1 (zero retries)", got)
	}
	if got := eng.snapCreated.Load(); got != 1 {
		t.Fatalf("NewListSnapshot called %d times, want 1", got)
	}
	// Must see the exact pre-cut snapshot: 50 seed items (including seed-000!) + overlay-1 = 51 items,
	// and MUST NOT see concurrent-after-cut!
	if len(items) != 51 {
		t.Fatalf("len(items) = %d, want 51", len(items))
	}
	if items[0].ID != "seed-000" || items[50].ID != "overlay-1" {
		t.Fatalf("unexpected boundary items: first=%q last=%q", items[0].ID, items[50].ID)
	}
	if meta.LastSeq != items[50].Seq {
		t.Fatalf("meta.LastSeq = %d, want %d", meta.LastSeq, items[50].Seq)
	}

	// Concurrent stress: continuous writers + Commit/Apply while readers Peek.
	midScanCommit = nil
	eng.scanCalls.Store(0)
	eng.snapCreated.Store(0)

	stop := make(chan struct{})
	var writerWG sync.WaitGroup
	writerWG.Add(1)
	go func() {
		defer writerWG.Done()
		for i := 0; ; i++ {
			select {
			case <-stop:
				return
			default:
			}
			id := fmt.Sprintf("stress-%d", i)
			_, _ = tbl.Push(ctx, kvstore.PushReq{
				Key:  listKey,
				Item: kvstore.Item{ID: id, Value: []byte(`"payload"`)},
			})
			log.mu.Lock()
			cur := log.next
			log.mu.Unlock()
			if i%3 == 0 {
				_ = tbl.Commit(cur)
			} else {
				tbl.AdvanceCommit(cur)
			}
			if i > 10 && i%5 == 0 {
				_ = tbl.Remove(ctx, kvstore.RemoveReq{
					Key: listKey,
					IDs: []string{fmt.Sprintf("stress-%d", i-10)},
				})
			}
		}
	}()

	const peekIters = 40
	for i := 0; i < peekIters; i++ {
		got, gotMeta, _, err := tbl.PeekRangeBoundedWithMeta(ctx, listKey, 0, 0, kvstore.NoMaxSeq, 0, 0)
		if err != nil {
			t.Fatalf("stress Peek %d: %v", i, err)
		}
		for j := 1; j < len(got); j++ {
			if got[j].Seq <= got[j-1].Seq {
				t.Fatalf("stress Peek %d: non-monotonic seqs %d -> %d", i, got[j-1].Seq, got[j].Seq)
			}
		}
		if len(got) > 0 && got[len(got)-1].Seq > gotMeta.LastSeq {
			t.Fatalf("stress Peek %d: item seq %d > meta.LastSeq %d", i, got[len(got)-1].Seq, gotMeta.LastSeq)
		}
	}
	close(stop)
	writerWG.Wait()

	if scans := eng.scanCalls.Load(); scans > peekIters {
		t.Fatalf("stress Peeks ran %d snapshot scans for %d peeks (expected <= %d, zero retries)", scans, peekIters, peekIters)
	}
}

// TestPebbleGetViewWithMaxBytesZeroValueLoadOnOversized verifies Fix #10:
// oversized live keys and expired keys are rejected via 40-byte suffixMeta
// without seeking or loading the suffixValue blob from Pebble.
func TestPebbleGetViewWithMaxBytesZeroValueLoadOnOversized(t *testing.T) {
	ctx := context.Background()
	clk := sim.NewSimClock(time.Date(2026, 12, 5, 0, 0, 0, 0, time.UTC))

	peb, err := kvpebble.Open(kvpebble.Options{Dir: t.TempDir()})
	if err != nil {
		t.Fatalf("kvpebble.Open: %v", err)
	}
	defer func() { _ = peb.Close() }()

	log := &immediateTestLog{}
	tbl, err := kvengine.NewTable(kvengine.TableOptions{
		Engine: peb,
		Log:    log,
		Clock:  clk,
	})
	if err != nil {
		t.Fatalf("NewTable: %v", err)
	}

	var tenant [32]byte
	tenant[0] = 0x77
	kBig, err := kvstore.NewKey(tenant, kvstore.KindValue, "ns", "big-val")
	if err != nil {
		t.Fatalf("NewKey: %v", err)
	}
	payload := bytes.Repeat([]byte("Z"), 128<<10)
	if _, err := tbl.Set(ctx, kvstore.SetReq{
		Key:   kBig,
		Value: payload,
		TTL:   time.Hour,
	}); err != nil {
		t.Fatalf("Set: %v", err)
	}
	if err := tbl.Commit(log.next); err != nil {
		t.Fatalf("Commit: %v", err)
	}

	beforeReads := peb.ValueReads()

	// Oversized control-lane check: must return ErrTooLarge with ZERO Pebble value reads.
	err = tbl.GetViewWithMaxBytes(ctx, kBig, 4<<10, func(kvstore.Meta, []byte) error {
		t.Fatal("callback must not be invoked for oversized value")
		return nil
	})
	if !errors.Is(err, kvstore.ErrTooLarge) {
		t.Fatalf("GetViewWithMaxBytes(4KiB) = %v, want ErrTooLarge", err)
	}
	if got := peb.ValueReads() - beforeReads; got != 0 {
		t.Fatalf("oversized GetViewWithMaxBytes performed %d Pebble value reads, want 0", got)
	}

	// Bulk-lane check: must read the value exactly once and match payload.
	var gotVal []byte
	err = tbl.GetViewWithMaxBytes(ctx, kBig, 256<<10, func(m kvstore.Meta, val []byte) error {
		if m.ValueLen != uint32(len(payload)) {
			t.Fatalf("meta.ValueLen = %d, want %d", m.ValueLen, len(payload))
		}
		gotVal = bytes.Clone(val)
		return nil
	})
	if err != nil {
		t.Fatalf("GetViewWithMaxBytes(256KiB): %v", err)
	}
	if !bytes.Equal(gotVal, payload) {
		t.Fatal("payload mismatch")
	}
	if got := peb.ValueReads() - beforeReads; got != 1 {
		t.Fatalf("bulk GetViewWithMaxBytes performed %d Pebble value reads, want 1", got)
	}

	// Advance clock past TTL: expired oversized key must return ErrNotFound with ZERO value reads.
	clk.Advance(2 * time.Hour)
	beforeExpired := peb.ValueReads()
	err = tbl.GetViewWithMaxBytes(ctx, kBig, 4<<10, func(kvstore.Meta, []byte) error {
		t.Fatal("callback must not be invoked for expired value")
		return nil
	})
	if !errors.Is(err, kvstore.ErrNotFound) {
		t.Fatalf("expired oversized GetViewWithMaxBytes = %v, want ErrNotFound", err)
	}
	if got := peb.ValueReads() - beforeExpired; got != 0 {
		t.Fatalf("expired oversized GetViewWithMaxBytes performed %d Pebble value reads, want 0", got)
	}
}
