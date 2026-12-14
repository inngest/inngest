package engine

import (
	"bytes"
	"context"
	"errors"
	"math"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/inngest/inngest/pkg/experimental/statestore/record"
	"github.com/inngest/inngest/pkg/experimental/statestore/sim"
	"github.com/inngest/inngest/pkg/experimental/statestore/sys"
	"github.com/inngest/inngest/pkg/experimental/statestore/wal"
)

const uncommittedWaitTimeout = 80 * time.Millisecond

func waitBlockCtx(ctx context.Context) (context.Context, context.CancelFunc) {
	return context.WithTimeout(ctx, uncommittedWaitTimeout)
}

func requireBlocksBeforeCommit(t *testing.T, op string, fn func(ctx context.Context) error) {
	t.Helper()
	wctx, cancel := waitBlockCtx(context.Background())
	defer cancel()
	if err := fn(wctx); !errors.Is(err, context.DeadlineExceeded) {
		t.Fatalf("%s returned %v before commit, want context.DeadlineExceeded", op, err)
	}
}

func commitAsyncAndWait(t *testing.T, m *markerTestEngine, tailLSN uint64, fn func(ctx context.Context) error) error {
	t.Helper()
	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
	defer cancel()
	done := make(chan error, 1)
	go func() {
		done <- fn(ctx)
	}()
	// Give the goroutine a brief window to park in waitCommittedLSN before advancing commit.
	time.Sleep(20 * time.Millisecond)
	select {
	case err := <-done:
		t.Fatalf("operation returned %v before SetCommittedLSN(%d)", err, tailLSN)
	default:
	}
	m.commit.Store(true)
	m.eng.SetCommittedLSN(tailLSN)
	select {
	case err := <-done:
		return err
	case <-ctx.Done():
		t.Fatalf("operation did not unblock after SetCommittedLSN(%d)", tailLSN)
		return nil
	}
}

func TestUncommittedReturnRecordMailboxWait(t *testing.T) {
	t.Run("require_pending_batch_saved", func(t *testing.T) {
		ctx := context.Background()
		m := newMarkerTestEngine(t, 9200)
		id := makeFenceTestRunID(9201)
		if _, err := m.eng.CreateRecord(ctx, makeFenceTestCreateState(id, "rmw-batch-saved")); err != nil {
			t.Fatalf("Create: %v", err)
		}
		if err := m.eng.SetPending(ctx, id, []string{"w1"}); err != nil {
			t.Fatalf("SetPending: %v", err)
		}
		term, committed, _, hash := m.eng.WALState()

		// Stage an uncommitted AppendItem for w1: removes w1 from pending and saves step w1.
		m.commit.Store(false)
		_, err := engAppendItem(ctx, m.eng, id, "w1", []byte(`"saved"`), 0)
		requireOutcomeUnknown(t, "AppendItem", err)

		waitReq := record.MailboxWait{
			Mailbox:        "mb",
			WaitID:         "w1",
			RequirePending: true,
			Batch:          &record.MailboxBatch{Drain: true},
		}
		requireBlocksBeforeCommit(t, "RecordMailboxWait(batch saved)", func(wctx context.Context) error {
			wake, wErr := m.eng.RecordMailboxWait(wctx, id, waitReq)
			if wErr == nil {
				t.Errorf("unexpected premature wake=%+v", wake)
			}
			return wErr
		})

		// Rollback variant: after truncating the uncommitted AppendItem, w1 is still pending
		// and not saved, so RecordMailboxWait drains and writes its own WAL record.
		m.rollBackTo(t, term, committed, hash)
		wake, err := m.eng.RecordMailboxWait(ctx, id, waitReq)
		if err != nil {
			t.Fatalf("RecordMailboxWait after rollback: %v", err)
		}
		if wake == nil || wake.Ended {
			t.Fatalf("wake after rollback = %+v, want non-ended wake", wake)
		}
		items, err := m.eng.LoadItemsByID(ctx, id, []string{"w1"})
		if err != nil {
			t.Fatalf("LoadItemsByID: %v", err)
		}
		if want := string(encodeMailboxCutValue("")); string(items["w1"]) != want {
			t.Fatalf("w1 item after rollback drain = %q, want %q", items["w1"], want)
		}

		// Commit resolution variant: stage uncommitted AppendItem on a second wait and commit it.
		if err := m.eng.SetPending(ctx, id, []string{"w2"}); err != nil {
			t.Fatalf("SetPending w2: %v", err)
		}
		m.commit.Store(false)
		_, err = engAppendItem(ctx, m.eng, id, "w2", []byte(`"saved2"`), 0)
		requireOutcomeUnknown(t, "AppendItem w2", err)
		_, tailLSN, _, _ := m.eng.WALState()

		waitReq2 := record.MailboxWait{
			Mailbox:        "mb",
			WaitID:         "w2",
			RequirePending: true,
			Batch:          &record.MailboxBatch{Drain: true},
		}
		var wake2 *record.MailboxWake
		err = commitAsyncAndWait(t, m, tailLSN, func(wctx context.Context) error {
			var wErr error
			wake2, wErr = m.eng.RecordMailboxWait(wctx, id, waitReq2)
			return wErr
		})
		if err != nil {
			t.Fatalf("RecordMailboxWait after commit: %v", err)
		}
		if wake2 == nil || wake2.Ended || wake2.Wait.WaitID != "w2" {
			t.Fatalf("wake2 after commit = %+v, want saved batch wake for w2", wake2)
		}
	})

	t.Run("require_pending_single_answered", func(t *testing.T) {
		ctx := context.Background()
		m := newMarkerTestEngine(t, 9210)
		id := makeFenceTestRunID(9211)
		if _, err := m.eng.CreateRecord(ctx, makeFenceTestCreateState(id, "rmw-single-answered")); err != nil {
			t.Fatalf("Create: %v", err)
		}
		if err := m.eng.SetPending(ctx, id, []string{"w1"}); err != nil {
			t.Fatalf("SetPending: %v", err)
		}
		if _, err := m.eng.SaveMailboxItem(ctx, id, record.MailboxAppendReq{
			Mailbox: "mb",
			ItemID:  "m1",
			Value:   []byte(`"msg1"`),
			ItemTag: "mb",
		}); err != nil {
			t.Fatalf("SaveMailboxItem: %v", err)
		}

		// Stage an uncommitted RecordMailboxWait that answers w1 with m1 and removes w1 from pending.
		m.commit.Store(false)
		waitReq := record.MailboxWait{
			Mailbox:        "mb",
			WaitID:         "w1",
			RequirePending: true,
		}
		_, err := m.eng.RecordMailboxWait(ctx, id, waitReq)
		requireOutcomeUnknown(t, "RecordMailboxWait(first)", err)
		_, tailLSN, _, _ := m.eng.WALState()

		requireBlocksBeforeCommit(t, "RecordMailboxWait(single answered)", func(wctx context.Context) error {
			wake, wErr := m.eng.RecordMailboxWait(wctx, id, waitReq)
			if wErr == nil {
				t.Errorf("unexpected premature wake=%+v", wake)
			}
			return wErr
		})

		var wake *record.MailboxWake
		err = commitAsyncAndWait(t, m, tailLSN, func(wctx context.Context) error {
			var wErr error
			wake, wErr = m.eng.RecordMailboxWait(wctx, id, waitReq)
			return wErr
		})
		if err != nil {
			t.Fatalf("RecordMailboxWait after commit: %v", err)
		}
		if wake == nil || wake.Ended || wake.ItemID != "m1" {
			t.Fatalf("wake after commit = %+v, want ItemID=m1", wake)
		}
	})

	t.Run("require_pending_ended", func(t *testing.T) {
		ctx := context.Background()
		m := newMarkerTestEngine(t, 9220)
		id := makeFenceTestRunID(9221)
		if _, err := m.eng.CreateRecord(ctx, makeFenceTestCreateState(id, "rmw-ended")); err != nil {
			t.Fatalf("Create: %v", err)
		}
		if err := m.eng.SetPending(ctx, id, []string{"w1"}); err != nil {
			t.Fatalf("SetPending: %v", err)
		}
		term, committed, _, hash := m.eng.WALState()

		// Stage an uncommitted SetPending that removes w1 from pending.
		m.commit.Store(false)
		requireOutcomeUnknown(t, "SetPending(nil)", m.eng.SetPending(ctx, id, nil))

		waitReq := record.MailboxWait{
			Mailbox:        "mb",
			WaitID:         "w1",
			RequirePending: true,
		}
		requireBlocksBeforeCommit(t, "RecordMailboxWait(ended)", func(wctx context.Context) error {
			wake, wErr := m.eng.RecordMailboxWait(wctx, id, waitReq)
			if wErr == nil {
				t.Errorf("unexpected premature wake=%+v", wake)
			}
			return wErr
		})

		// After rollback, w1 is still pending so RecordMailboxWait registers the wait (wake == nil).
		m.rollBackTo(t, term, committed, hash)
		wake, err := m.eng.RecordMailboxWait(ctx, id, waitReq)
		if err != nil {
			t.Fatalf("RecordMailboxWait after rollback: %v", err)
		}
		if wake != nil {
			t.Fatalf("wake after rollback = %+v, want nil (wait registered)", wake)
		}
	})

	t.Run("chunk_too_large", func(t *testing.T) {
		ctx := context.Background()
		m := newMarkerTestEngine(t, 9230)
		id := makeFenceTestRunID(9231)
		cs := makeFenceTestCreateState(id, "rmw-chunk-too-large")
		if _, err := m.eng.CreateRecord(ctx, cs); err != nil {
			t.Fatalf("Create: %v", err)
		}
		term, committed, _, hash := m.eng.WALState()

		// Stage an uncommitted Migrate pushing StateSize to MaxUint32.
		m.commit.Store(false)
		mig := cs
		mig.ReplaceIfExists = true
		mig.Meta.StateSize = math.MaxUint32
		_, err := m.eng.CreateRecord(ctx, mig)
		requireOutcomeUnknown(t, "Migrate(MaxUint32)", err)

		waitReq := record.MailboxWait{
			Mailbox: "mb",
			WaitID:  "w1",
			Batch:   &record.MailboxBatch{Drain: true},
		}
		requireBlocksBeforeCommit(t, "RecordMailboxWait(ErrChunkTooLarge)", func(wctx context.Context) error {
			_, wErr := m.eng.RecordMailboxWait(wctx, id, waitReq)
			return wErr
		})

		// Rollback restores small StateSize so RecordMailboxWait succeeds.
		m.rollBackTo(t, term, committed, hash)
		wake, err := m.eng.RecordMailboxWait(ctx, id, waitReq)
		if err != nil || wake == nil {
			t.Fatalf("RecordMailboxWait after rollback: wake=%+v err=%v", wake, err)
		}

		// Commit path: re-stage MaxUint32 Migrate and verify ErrChunkTooLarge after commit.
		m.commit.Store(false)
		_, err = m.eng.CreateRecord(ctx, mig)
		requireOutcomeUnknown(t, "Migrate(MaxUint32) 2", err)
		_, tailLSN, _, _ := m.eng.WALState()

		waitReq2 := record.MailboxWait{
			Mailbox: "mb",
			WaitID:  "w2",
			Batch:   &record.MailboxBatch{Drain: true},
		}
		err = commitAsyncAndWait(t, m, tailLSN, func(wctx context.Context) error {
			_, wErr := m.eng.RecordMailboxWait(wctx, id, waitReq2)
			return wErr
		})
		if !errors.Is(err, ErrChunkTooLarge) {
			t.Fatalf("RecordMailboxWait after commit err = %v, want ErrChunkTooLarge", err)
		}
	})
}

func TestUncommittedReturnPutSubRecordAggregateExceeded(t *testing.T) {
	ctx := context.Background()
	m := newMarkerTestEngine(t, 9240)
	id := makeFenceTestRunID(9241)
	if _, err := m.eng.CreateRecord(ctx, makeFenceTestCreateState(id, "put-sub-agg")); err != nil {
		t.Fatalf("Create: %v", err)
	}
	term, committed, _, hash := m.eng.WALState()

	// Stage an uncommitted sub-record consuming 100 aggregate payload bytes.
	m.commit.Store(false)
	requireOutcomeUnknown(t, "PutSubRecord(sub1)", m.eng.PutSubRecord(ctx, id, record.PutSubRecordReq{
		Record: record.SubRecord{
			Label:   "l",
			Key:     "sub1",
			Status:  1,
			Payload: bytes.Repeat([]byte("a"), 100),
		},
	}))

	req2 := record.PutSubRecordReq{
		Record: record.SubRecord{
			Label:   "l",
			Key:     "sub2",
			Status:  1,
			Payload: bytes.Repeat([]byte("b"), 50),
		},
		MaxAggPayload:    120,
		RejectOnOverflow: false,
	}
	requireBlocksBeforeCommit(t, "PutSubRecord(ErrAggregateExceeded)", func(wctx context.Context) error {
		return m.eng.PutSubRecord(wctx, id, req2)
	})

	// Rollback clears sub1, so sub2 fits within MaxAggPayload=120 and succeeds.
	m.rollBackTo(t, term, committed, hash)
	if err := m.eng.PutSubRecord(ctx, id, req2); err != nil {
		t.Fatalf("PutSubRecord(sub2) after rollback: %v", err)
	}

	// Commit resolution: stage uncommitted sub3 (100 bytes), commit it, verify sub4 gets ErrAggregateExceeded.
	m.commit.Store(false)
	requireOutcomeUnknown(t, "PutSubRecord(sub3)", m.eng.PutSubRecord(ctx, id, record.PutSubRecordReq{
		Record: record.SubRecord{
			Label:   "l",
			Key:     "sub3",
			Status:  1,
			Payload: bytes.Repeat([]byte("c"), 100),
		},
	}))
	_, tailLSN, _, _ := m.eng.WALState()

	req4 := record.PutSubRecordReq{
		Record: record.SubRecord{
			Label:   "l",
			Key:     "sub4",
			Status:  1,
			Payload: bytes.Repeat([]byte("d"), 50),
		},
		MaxAggPayload:    120,
		RejectOnOverflow: false,
	}
	err := commitAsyncAndWait(t, m, tailLSN, func(wctx context.Context) error {
		return m.eng.PutSubRecord(wctx, id, req4)
	})
	if !errors.Is(err, record.ErrAggregateExceeded) {
		t.Fatalf("PutSubRecord(sub4) after commit err = %v, want ErrAggregateExceeded", err)
	}
}

func TestUncommittedReturnSetSubRecordStatusNotFound(t *testing.T) {
	ctx := context.Background()
	m := newMarkerTestEngine(t, 9250)
	id := makeFenceTestRunID(9251)
	cs := makeFenceTestCreateState(id, "set-sub-status")
	if _, err := m.eng.CreateRecord(ctx, cs); err != nil {
		t.Fatalf("Create: %v", err)
	}
	if err := m.eng.PutSubRecord(ctx, id, record.PutSubRecordReq{
		Record: record.SubRecord{Label: "l", Key: "sub1", Status: 1, Payload: []byte("p")},
	}); err != nil {
		t.Fatalf("PutSubRecord: %v", err)
	}
	term, committed, _, hash := m.eng.WALState()

	// Stage an uncommitted Migrate that wipes sub-records.
	m.commit.Store(false)
	mig := cs
	mig.ReplaceIfExists = true
	_, err := m.eng.CreateRecord(ctx, mig)
	requireOutcomeUnknown(t, "Migrate(empty subs)", err)

	requireBlocksBeforeCommit(t, "SetSubRecordStatus(ErrSubRecordNotFound)", func(wctx context.Context) error {
		return m.eng.SetSubRecordStatus(wctx, id, "sub1", 2, false)
	})

	// After rollback, sub1 still exists so SetSubRecordStatus succeeds.
	m.rollBackTo(t, term, committed, hash)
	if err := m.eng.SetSubRecordStatus(ctx, id, "sub1", 2, false); err != nil {
		t.Fatalf("SetSubRecordStatus after rollback: %v", err)
	}

	// Commit resolution: re-stage Migrate without sub1, commit it, verify ErrSubRecordNotFound.
	m.commit.Store(false)
	_, err = m.eng.CreateRecord(ctx, mig)
	requireOutcomeUnknown(t, "Migrate(empty subs) 2", err)
	_, tailLSN, _, _ := m.eng.WALState()

	err = commitAsyncAndWait(t, m, tailLSN, func(wctx context.Context) error {
		return m.eng.SetSubRecordStatus(wctx, id, "sub1", 3, false)
	})
	if !errors.Is(err, record.ErrSubRecordNotFound) {
		t.Fatalf("SetSubRecordStatus after commit err = %v, want ErrSubRecordNotFound", err)
	}
}

func TestUncommittedReturnSaveMailboxItemCaps(t *testing.T) {
	t.Run("max_items", func(t *testing.T) {
		ctx := context.Background()
		m := newMarkerTestEngine(t, 9260)
		id := makeFenceTestRunID(9261)
		if _, err := m.eng.CreateRecord(ctx, makeFenceTestCreateState(id, "smi-max-items")); err != nil {
			t.Fatalf("Create: %v", err)
		}
		term, committed, _, hash := m.eng.WALState()

		// Stage an uncommitted AppendItem pushing StepCount to 1.
		m.commit.Store(false)
		_, err := engAppendItem(ctx, m.eng, id, "s1", []byte(`"v"`), 0)
		requireOutcomeUnknown(t, "AppendItem", err)

		req := record.MailboxAppendReq{
			Mailbox:  "mb",
			ItemID:   "m1",
			Value:    []byte(`"msg"`),
			ItemTag:  "mb",
			MaxItems: 1,
		}
		requireBlocksBeforeCommit(t, "SaveMailboxItem(MaxItems)", func(wctx context.Context) error {
			_, wErr := m.eng.SaveMailboxItem(wctx, id, req)
			return wErr
		})

		// After rollback StepCount is 0, so SaveMailboxItem succeeds.
		m.rollBackTo(t, term, committed, hash)
		if _, err := m.eng.SaveMailboxItem(ctx, id, req); err != nil {
			t.Fatalf("SaveMailboxItem after rollback: %v", err)
		}

		// Commit resolution: stage second item uncommitted, verify MaxItems=2 blocks then rejects.
		m.commit.Store(false)
		_, err = engAppendItem(ctx, m.eng, id, "s2", []byte(`"v2"`), 0)
		requireOutcomeUnknown(t, "AppendItem s2", err)
		_, tailLSN, _, _ := m.eng.WALState()

		req2 := record.MailboxAppendReq{
			Mailbox:  "mb",
			ItemID:   "m2",
			Value:    []byte(`"msg2"`),
			ItemTag:  "mb",
			MaxItems: 2,
		}
		err = commitAsyncAndWait(t, m, tailLSN, func(wctx context.Context) error {
			_, wErr := m.eng.SaveMailboxItem(wctx, id, req2)
			return wErr
		})
		if !errors.Is(err, record.ErrLimitExceeded) {
			t.Fatalf("SaveMailboxItem after commit err = %v, want ErrLimitExceeded", err)
		}
	})

	t.Run("max_state_size", func(t *testing.T) {
		ctx := context.Background()
		m := newMarkerTestEngine(t, 9270)
		id := makeFenceTestRunID(9271)
		if _, err := m.eng.CreateRecord(ctx, makeFenceTestCreateState(id, "smi-max-state")); err != nil {
			t.Fatalf("Create: %v", err)
		}
		term, committed, _, hash := m.eng.WALState()

		// Stage an uncommitted AppendItem adding 200 bytes to StateSize.
		m.commit.Store(false)
		_, err := engAppendItem(ctx, m.eng, id, "s1", bytes.Repeat([]byte("x"), 200), 0)
		requireOutcomeUnknown(t, "AppendItem", err)

		req := record.MailboxAppendReq{
			Mailbox:      "mb",
			ItemID:       "m1",
			Value:        bytes.Repeat([]byte("y"), 50),
			ItemTag:      "mb",
			MaxStateSize: 220,
		}
		requireBlocksBeforeCommit(t, "SaveMailboxItem(MaxStateSize)", func(wctx context.Context) error {
			_, wErr := m.eng.SaveMailboxItem(wctx, id, req)
			return wErr
		})

		// After rollback, StateSize is small so SaveMailboxItem succeeds.
		m.rollBackTo(t, term, committed, hash)
		if _, err := m.eng.SaveMailboxItem(ctx, id, req); err != nil {
			t.Fatalf("SaveMailboxItem after rollback: %v", err)
		}

		// Commit resolution.
		m.commit.Store(false)
		_, err = engAppendItem(ctx, m.eng, id, "s2", bytes.Repeat([]byte("z"), 200), 0)
		requireOutcomeUnknown(t, "AppendItem s2", err)
		_, tailLSN, _, _ := m.eng.WALState()

		req2 := record.MailboxAppendReq{
			Mailbox:      "mb",
			ItemID:       "m2",
			Value:        bytes.Repeat([]byte("y"), 50),
			ItemTag:      "mb",
			MaxStateSize: 220,
		}
		err = commitAsyncAndWait(t, m, tailLSN, func(wctx context.Context) error {
			_, wErr := m.eng.SaveMailboxItem(wctx, id, req2)
			return wErr
		})
		if !errors.Is(err, record.ErrAggregateExceeded) {
			t.Fatalf("SaveMailboxItem after commit err = %v, want ErrAggregateExceeded", err)
		}
	})

	t.Run("chunk_too_large_direct", func(t *testing.T) {
		ctx := context.Background()
		m := newMarkerTestEngine(t, 9280)
		id := makeFenceTestRunID(9281)
		cs := makeFenceTestCreateState(id, "smi-chunk-direct")
		if _, err := m.eng.CreateRecord(ctx, cs); err != nil {
			t.Fatalf("Create: %v", err)
		}
		term, committed, _, hash := m.eng.WALState()

		m.commit.Store(false)
		mig := cs
		mig.ReplaceIfExists = true
		mig.Meta.StateSize = math.MaxUint32
		_, err := m.eng.CreateRecord(ctx, mig)
		requireOutcomeUnknown(t, "Migrate(MaxUint32)", err)

		req := record.MailboxAppendReq{
			Mailbox: "mb",
			ItemID:  "m1",
			Value:   []byte(`"x"`),
			ItemTag: "mb",
		}
		requireBlocksBeforeCommit(t, "SaveMailboxItem(ErrChunkTooLarge direct)", func(wctx context.Context) error {
			_, wErr := m.eng.SaveMailboxItem(wctx, id, req)
			return wErr
		})

		m.rollBackTo(t, term, committed, hash)
		if _, err := m.eng.SaveMailboxItem(ctx, id, req); err != nil {
			t.Fatalf("SaveMailboxItem after rollback: %v", err)
		}

		m.commit.Store(false)
		_, err = m.eng.CreateRecord(ctx, mig)
		requireOutcomeUnknown(t, "Migrate(MaxUint32) 2", err)
		_, tailLSN, _, _ := m.eng.WALState()

		req2 := record.MailboxAppendReq{
			Mailbox: "mb",
			ItemID:  "m2",
			Value:   []byte(`"x"`),
			ItemTag: "mb",
		}
		err = commitAsyncAndWait(t, m, tailLSN, func(wctx context.Context) error {
			_, wErr := m.eng.SaveMailboxItem(wctx, id, req2)
			return wErr
		})
		if !errors.Is(err, ErrChunkTooLarge) {
			t.Fatalf("SaveMailboxItem after commit err = %v, want ErrChunkTooLarge", err)
		}
	})

	t.Run("chunk_too_large_batch_cut", func(t *testing.T) {
		ctx := context.Background()
		m := newMarkerTestEngine(t, 9290)
		id := makeFenceTestRunID(9291)
		cs := makeFenceTestCreateState(id, "smi-chunk-cut")
		if _, err := m.eng.CreateRecord(ctx, cs); err != nil {
			t.Fatalf("Create: %v", err)
		}
		batchWait := record.MailboxWait{
			Mailbox: "mb",
			WaitID:  "w1",
			Batch:   &record.MailboxBatch{},
		}
		if _, err := m.eng.RecordMailboxWait(ctx, id, batchWait); err != nil {
			t.Fatalf("RecordMailboxWait: %v", err)
		}
		term, committed, _, hash := m.eng.WALState()

		// Stage an uncommitted Migrate with StateSize = MaxUint32 - 3 and the batch wait intact:
		// adding a 2-byte message passes the direct StateSize check (MaxUint32 - 1 <= MaxUint32),
		// then encoding cut `"m1"` (4 bytes) overflows MaxUint32 at the batch-cut check.
		m.commit.Store(false)
		mig := cs
		mig.ReplaceIfExists = true
		mig.Meta.StateSize = math.MaxUint32 - 3
		mig.MailboxWaits = record.MailboxWaitSet{Waits: []record.MailboxWait{batchWait}}
		_, err := m.eng.CreateRecord(ctx, mig)
		requireOutcomeUnknown(t, "Migrate(MaxUint32-3)", err)

		req := record.MailboxAppendReq{
			Mailbox: "mb",
			ItemID:  "m1",
			Value:   []byte("ab"),
			ItemTag: "mb",
		}
		requireBlocksBeforeCommit(t, "SaveMailboxItem(ErrChunkTooLarge batch cut)", func(wctx context.Context) error {
			_, wErr := m.eng.SaveMailboxItem(wctx, id, req)
			return wErr
		})

		// Rollback restores small StateSize, so SaveMailboxItem succeeds and wakes the batch wait.
		m.rollBackTo(t, term, committed, hash)
		wake, err := m.eng.SaveMailboxItem(ctx, id, req)
		if err != nil || wake == nil || wake.Wait.WaitID != "w1" {
			t.Fatalf("SaveMailboxItem after rollback: wake=%+v err=%v", wake, err)
		}

		// Commit resolution.
		m.commit.Store(false)
		_, err = m.eng.CreateRecord(ctx, mig)
		requireOutcomeUnknown(t, "Migrate(MaxUint32-3) 2", err)
		_, tailLSN, _, _ := m.eng.WALState()

		err = commitAsyncAndWait(t, m, tailLSN, func(wctx context.Context) error {
			_, wErr := m.eng.SaveMailboxItem(wctx, id, req)
			return wErr
		})
		if !errors.Is(err, ErrChunkTooLarge) {
			t.Fatalf("SaveMailboxItem batch cut after commit err = %v, want ErrChunkTooLarge", err)
		}
	})
}

func TestUncommittedReturnTimeoutMailboxWait(t *testing.T) {
	t.Run("missing_wait_after_uncommitted_delete", func(t *testing.T) {
		ctx := context.Background()
		m := newMarkerTestEngine(t, 9300)
		id := makeFenceTestRunID(9301)
		if _, err := m.eng.CreateRecord(ctx, makeFenceTestCreateState(id, "tmw-missing")); err != nil {
			t.Fatalf("Create: %v", err)
		}
		if _, err := m.eng.RecordMailboxWait(ctx, id, record.MailboxWait{
			Mailbox: "mb",
			WaitID:  "w1",
		}); err != nil {
			t.Fatalf("RecordMailboxWait: %v", err)
		}
		term, committed, _, hash := m.eng.WALState()

		// Uncommitted DeleteMailboxWait removes w1 from DRAM.
		m.commit.Store(false)
		requireOutcomeUnknown(t, "DeleteMailboxWait", m.eng.DeleteMailboxWait(ctx, id, "mb", "w1"))

		requireBlocksBeforeCommit(t, "TimeoutMailboxWait(!exists)", func(wctx context.Context) error {
			wake, wErr := m.eng.TimeoutMailboxWait(wctx, id, "mb", "w1", []byte(`"to"`))
			if wErr == nil {
				t.Errorf("unexpected premature return wake=%+v", wake)
			}
			return wErr
		})

		// After rollback, w1 is still waiting so TimeoutMailboxWait times it out.
		m.rollBackTo(t, term, committed, hash)
		wake, err := m.eng.TimeoutMailboxWait(ctx, id, "mb", "w1", []byte(`"to"`))
		if err != nil || wake == nil || !wake.TimedOut {
			t.Fatalf("TimeoutMailboxWait after rollback: wake=%+v err=%v", wake, err)
		}
	})

	t.Run("mismatched_wait_id", func(t *testing.T) {
		ctx := context.Background()
		m := newMarkerTestEngine(t, 9310)
		id := makeFenceTestRunID(9311)
		if _, err := m.eng.CreateRecord(ctx, makeFenceTestCreateState(id, "tmw-mismatch")); err != nil {
			t.Fatalf("Create: %v", err)
		}
		if _, err := m.eng.RecordMailboxWait(ctx, id, record.MailboxWait{
			Mailbox: "mb",
			WaitID:  "w1",
		}); err != nil {
			t.Fatalf("RecordMailboxWait w1: %v", err)
		}

		// Uncommitted RecordMailboxWait replaces w1 with w2.
		m.commit.Store(false)
		_, err := m.eng.RecordMailboxWait(ctx, id, record.MailboxWait{
			Mailbox: "mb",
			WaitID:  "w2",
		})
		requireOutcomeUnknown(t, "RecordMailboxWait w2", err)
		_, tailLSN, _, _ := m.eng.WALState()

		requireBlocksBeforeCommit(t, "TimeoutMailboxWait(waitID mismatch)", func(wctx context.Context) error {
			wake, wErr := m.eng.TimeoutMailboxWait(wctx, id, "mb", "w1", []byte(`"to"`))
			if wErr == nil {
				t.Errorf("unexpected premature return wake=%+v", wake)
			}
			return wErr
		})

		var wake *record.MailboxWake
		err = commitAsyncAndWait(t, m, tailLSN, func(wctx context.Context) error {
			var wErr error
			wake, wErr = m.eng.TimeoutMailboxWait(wctx, id, "mb", "w1", []byte(`"to"`))
			return wErr
		})
		if err != nil || wake != nil {
			t.Fatalf("TimeoutMailboxWait after commit: wake=%+v err=%v, want (nil, nil)", wake, err)
		}
	})

	t.Run("chunk_too_large", func(t *testing.T) {
		ctx := context.Background()
		m := newMarkerTestEngine(t, 9320)
		id := makeFenceTestRunID(9321)
		cs := makeFenceTestCreateState(id, "tmw-chunk")
		if _, err := m.eng.CreateRecord(ctx, cs); err != nil {
			t.Fatalf("Create: %v", err)
		}
		wait := record.MailboxWait{Mailbox: "mb", WaitID: "w1"}
		if _, err := m.eng.RecordMailboxWait(ctx, id, wait); err != nil {
			t.Fatalf("RecordMailboxWait: %v", err)
		}
		term, committed, _, hash := m.eng.WALState()

		m.commit.Store(false)
		mig := cs
		mig.ReplaceIfExists = true
		mig.Meta.StateSize = math.MaxUint32
		mig.MailboxWaits = record.MailboxWaitSet{Waits: []record.MailboxWait{wait}}
		_, err := m.eng.CreateRecord(ctx, mig)
		requireOutcomeUnknown(t, "Migrate(MaxUint32)", err)

		requireBlocksBeforeCommit(t, "TimeoutMailboxWait(ErrChunkTooLarge)", func(wctx context.Context) error {
			_, wErr := m.eng.TimeoutMailboxWait(wctx, id, "mb", "w1", []byte(`"to"`))
			return wErr
		})

		m.rollBackTo(t, term, committed, hash)
		wake, err := m.eng.TimeoutMailboxWait(ctx, id, "mb", "w1", []byte(`"to"`))
		if err != nil || wake == nil || !wake.TimedOut {
			t.Fatalf("TimeoutMailboxWait after rollback: wake=%+v err=%v", wake, err)
		}

		// Commit resolution.
		m.commit.Store(false)
		_, err = m.eng.CreateRecord(ctx, mig)
		requireOutcomeUnknown(t, "Migrate(MaxUint32) 2", err)
		_, tailLSN, _, _ := m.eng.WALState()

		err = commitAsyncAndWait(t, m, tailLSN, func(wctx context.Context) error {
			_, wErr := m.eng.TimeoutMailboxWait(wctx, id, "mb", "w1", []byte(`"to"`))
			return wErr
		})
		if !errors.Is(err, ErrChunkTooLarge) {
			t.Fatalf("TimeoutMailboxWait after commit err = %v, want ErrChunkTooLarge", err)
		}
	})
}

func TestUncommittedReturnDeleteMailboxWait(t *testing.T) {
	t.Run("fast_path_uncommitted_delete", func(t *testing.T) {
		ctx := context.Background()
		m := newMarkerTestEngine(t, 9330)
		id := makeFenceTestRunID(9331)
		if _, err := m.eng.CreateRecord(ctx, makeFenceTestCreateState(id, "dmw-del")); err != nil {
			t.Fatalf("Create: %v", err)
		}
		if _, err := m.eng.RecordMailboxWait(ctx, id, record.MailboxWait{
			Mailbox: "mb",
			WaitID:  "w1",
		}); err != nil {
			t.Fatalf("RecordMailboxWait: %v", err)
		}
		term, committed, _, hash := m.eng.WALState()

		// Uncommitted DeleteRecord transitions the slot to TierTombstone (!IsLive).
		m.commit.Store(false)
		requireOutcomeUnknown(t, "DeleteRecord", engDelete(ctx, m.eng, id))

		requireBlocksBeforeCommit(t, "DeleteMailboxWait(fast path tombstoned)", func(wctx context.Context) error {
			return m.eng.DeleteMailboxWait(wctx, id, "mb", "w1")
		})

		// After rollback, the run and its wait exist again; DeleteMailboxWait deletes the wait.
		m.rollBackTo(t, term, committed, hash)
		if err := m.eng.DeleteMailboxWait(ctx, id, "mb", "w1"); err != nil {
			t.Fatalf("DeleteMailboxWait after rollback: %v", err)
		}
		ws, err := engLoadMailboxWaits(ctx, m.eng, id)
		if err != nil {
			t.Fatalf("LoadMailboxWaits: %v", err)
		}
		if len(ws.Waits) != 0 {
			t.Fatalf("waits after DeleteMailboxWait = %+v, want empty", ws.Waits)
		}
	})

	t.Run("fast_path_uncommitted_no_inbox", func(t *testing.T) {
		ctx := context.Background()
		m := newMarkerTestEngine(t, 9340)
		id := makeFenceTestRunID(9341)
		cs := makeFenceTestCreateState(id, "dmw-no-inbox")
		if _, err := m.eng.CreateRecord(ctx, cs); err != nil {
			t.Fatalf("Create: %v", err)
		}
		if _, err := m.eng.RecordMailboxWait(ctx, id, record.MailboxWait{
			Mailbox: "mb",
			WaitID:  "w1",
		}); err != nil {
			t.Fatalf("RecordMailboxWait: %v", err)
		}

		// Uncommitted Migrate clears HasInbox().
		m.commit.Store(false)
		mig := cs
		mig.ReplaceIfExists = true
		_, err := m.eng.CreateRecord(ctx, mig)
		requireOutcomeUnknown(t, "Migrate(no inbox)", err)
		_, tailLSN, _, _ := m.eng.WALState()

		requireBlocksBeforeCommit(t, "DeleteMailboxWait(fast path !HasInbox)", func(wctx context.Context) error {
			return m.eng.DeleteMailboxWait(wctx, id, "mb", "w1")
		})

		err = commitAsyncAndWait(t, m, tailLSN, func(wctx context.Context) error {
			return m.eng.DeleteMailboxWait(wctx, id, "mb", "w1")
		})
		if err != nil {
			t.Fatalf("DeleteMailboxWait after commit: %v", err)
		}
	})

	t.Run("write_path_invalid_inbox_handle", func(t *testing.T) {
		ctx := context.Background()
		m := newMarkerTestEngine(t, 9350)
		id := makeFenceTestRunID(9351)
		if _, err := m.eng.CreateRecord(ctx, makeFenceTestCreateState(id, "dmw-invalid-handle")); err != nil {
			t.Fatalf("Create: %v", err)
		}

		// Stage an uncommitted UpdateRecordMeta on a run whose hdr.InboxHandle == InvalidHandle.
		m.commit.Store(false)
		requireOutcomeUnknown(t, "UpdateRecordMeta", m.eng.UpdateRecordMeta(ctx, id, testMetaPatch(42, time.Unix(1_700_000_000, 0).UTC(), false, false)))
		_, tailLSN, _, _ := m.eng.WALState()

		// Mark HasInbox=true on the index entry so DeleteMailboxWait passes the RLock fast path
		// and exercises the hdr.InboxHandle == InvalidHandle check inside the write-locked loop.
		sp, bi, ok := m.eng.index.tryLockSprig(id)
		if !ok {
			t.Fatalf("tryLockSprig failed")
		}
		_, ent, found := sp.findLocked(bi, id)
		if !found {
			sp.mu.Unlock()
			t.Fatalf("run not found")
		}
		ent.SetHasInbox(true)
		sp.mu.Unlock()

		requireBlocksBeforeCommit(t, "DeleteMailboxWait(InboxHandle == InvalidHandle)", func(wctx context.Context) error {
			return m.eng.DeleteMailboxWait(wctx, id, "mb", "w1")
		})

		err := commitAsyncAndWait(t, m, tailLSN, func(wctx context.Context) error {
			return m.eng.DeleteMailboxWait(wctx, id, "mb", "w1")
		})
		if err != nil {
			t.Fatalf("DeleteMailboxWait after commit: %v", err)
		}
	})
}

func TestUncommittedReturnCreateRecordLoadStateSections(t *testing.T) {
	ctx := context.Background()
	m := newMarkerTestEngine(t, 9360)
	id := makeFenceTestRunID(9361)
	cs := makeFenceTestCreateState(id, "create-cold-delta")
	if _, err := m.eng.CreateRecord(ctx, cs); err != nil {
		t.Fatalf("Create: %v", err)
	}
	// Flush run to cold so it is non-pure-hot.
	if err := m.eng.FlushRun(id); err != nil {
		t.Fatalf("FlushRun: %v", err)
	}

	// Stage an uncommitted UpdateRecordMeta that turns the run into TierColdWithHotDelta
	// with AuxVersion=88 in uncommitted DRAM.
	m.commit.Store(false)
	requireOutcomeUnknown(t, "UpdateRecordMeta", m.eng.UpdateRecordMeta(ctx, id, testMetaPatch(88, time.Unix(1_700_000_000, 0).UTC(), false, false)))
	_, tailLSN, _, _ := m.eng.WALState()

	// 1. Direct test of loadStateSectionsUnlocked (the exact window after CreateRecord unlocks sp.mu).
	hint := uint32(m.eng.index.SprigFor(id))
	requireBlocksBeforeCommit(t, "loadStateSectionsUnlocked(TierColdWithHotDelta)", func(wctx context.Context) error {
		m.eng.lifecycleMu.RLock(hint)
		defer m.eng.lifecycleMu.RUnlock(hint)
		sec, err := m.eng.loadStateSectionsUnlocked(wctx, nil, id, hint)
		if err == nil {
			t.Errorf("loadStateSectionsUnlocked leaked uncommitted AuxVersion=%d", sec.Meta.AuxVersion)
		}
		return err
	})

	// 2. Full CreateRecord collision on TierColdWithHotDelta blocks before commit.
	requireBlocksBeforeCommit(t, "CreateRecord(ErrAlreadyExists on cold+delta)", func(wctx context.Context) error {
		sec, err := m.eng.CreateRecord(wctx, cs)
		if !errors.Is(err, context.DeadlineExceeded) {
			t.Errorf("CreateRecord returned sec.Meta.AuxVersion=%d err=%v before commit", sec.Meta.AuxVersion, err)
		}
		return err
	})

	// 3. Commit resolution through loadStateSectionsUnlocked returns the committed AuxVersion=88.
	var gotSec record.RecordSections
	err := commitAsyncAndWait(t, m, tailLSN, func(wctx context.Context) error {
		m.eng.lifecycleMu.RLock(hint)
		defer m.eng.lifecycleMu.RUnlock(hint)
		var lErr error
		gotSec, lErr = m.eng.loadStateSectionsUnlocked(wctx, nil, id, hint)
		return lErr
	})
	if err != nil {
		t.Fatalf("loadStateSectionsUnlocked after commit: %v", err)
	}
	if gotSec.Meta.AuxVersion != 88 {
		t.Fatalf("AuxVersion after commit = %d, want 88", gotSec.Meta.AuxVersion)
	}

	// 4. Rollback variant: stage another uncommitted UpdateRecordMeta(99), roll back, verify CreateRecord
	// returns ErrAlreadyExists with the rolled-back AuxVersion=88 (not 99).
	term, committed, _, hash := m.eng.WALState()
	m.commit.Store(false)
	requireOutcomeUnknown(t, "UpdateRecordMeta(99)", m.eng.UpdateRecordMeta(ctx, id, testMetaPatch(99, time.Unix(1_700_000_000, 0).UTC(), false, false)))
	requireBlocksBeforeCommit(t, "CreateRecord(after 2nd uncommitted meta)", func(wctx context.Context) error {
		_, err := m.eng.CreateRecord(wctx, cs)
		return err
	})
	m.rollBackTo(t, term, committed, hash)
	sec, err := m.eng.CreateRecord(ctx, cs)
	if !errors.Is(err, record.ErrAlreadyExists) {
		t.Fatalf("CreateRecord after rollback err = %v, want ErrAlreadyExists", err)
	}
	if sec.Meta.AuxVersion != 88 {
		t.Fatalf("CreateRecord after rollback AuxVersion = %d, want 88", sec.Meta.AuxVersion)
	}
}

func TestUncommittedReturnChunkTooLargeAppendAndClose(t *testing.T) {
	t.Run("append_item_chunk_too_large", func(t *testing.T) {
		ctx := context.Background()
		m := newMarkerTestEngine(t, 9370)
		id := makeFenceTestRunID(9371)
		cs := makeFenceTestCreateState(id, "append-chunk-too-large")
		if _, err := m.eng.CreateRecord(ctx, cs); err != nil {
			t.Fatalf("Create: %v", err)
		}
		term, committed, _, hash := m.eng.WALState()

		m.commit.Store(false)
		mig := cs
		mig.ReplaceIfExists = true
		mig.Meta.StateSize = math.MaxUint32
		_, err := m.eng.CreateRecord(ctx, mig)
		requireOutcomeUnknown(t, "Migrate(MaxUint32)", err)

		requireBlocksBeforeCommit(t, "AppendItem(ErrChunkTooLarge)", func(wctx context.Context) error {
			_, wErr := engAppendItem(wctx, m.eng, id, "s1", []byte(`"hello"`), 0)
			return wErr
		})

		m.rollBackTo(t, term, committed, hash)
		if _, err := engAppendItem(ctx, m.eng, id, "s1", []byte(`"hello"`), 0); err != nil {
			t.Fatalf("AppendItem after rollback: %v", err)
		}

		// Commit resolution.
		m.commit.Store(false)
		_, err = m.eng.CreateRecord(ctx, mig)
		requireOutcomeUnknown(t, "Migrate(MaxUint32) 2", err)
		_, tailLSN, _, _ := m.eng.WALState()

		err = commitAsyncAndWait(t, m, tailLSN, func(wctx context.Context) error {
			_, wErr := engAppendItem(wctx, m.eng, id, "s2", []byte(`"world"`), 0)
			return wErr
		})
		if !errors.Is(err, ErrChunkTooLarge) {
			t.Fatalf("AppendItem after commit err = %v, want ErrChunkTooLarge", err)
		}
	})

	t.Run("close_mailbox_chunk_too_large", func(t *testing.T) {
		ctx := context.Background()
		m := newMarkerTestEngine(t, 9380)
		id := makeFenceTestRunID(9381)
		cs := makeFenceTestCreateState(id, "close-mb-chunk-too-large")
		if _, err := m.eng.CreateRecord(ctx, cs); err != nil {
			t.Fatalf("Create: %v", err)
		}
		term, committed, _, hash := m.eng.WALState()

		m.commit.Store(false)
		mig := cs
		mig.ReplaceIfExists = true
		mig.Meta.StateSize = math.MaxUint32
		_, err := m.eng.CreateRecord(ctx, mig)
		requireOutcomeUnknown(t, "Migrate(MaxUint32)", err)

		closeReq := record.MailboxClose{Mailbox: "mb", ItemID: "close1"}
		requireBlocksBeforeCommit(t, "CloseMailbox(ErrChunkTooLarge)", func(wctx context.Context) error {
			_, _, wErr := m.eng.CloseMailbox(wctx, id, closeReq)
			return wErr
		})

		m.rollBackTo(t, term, committed, hash)
		if _, _, err := m.eng.CloseMailbox(ctx, id, closeReq); err != nil {
			t.Fatalf("CloseMailbox after rollback: %v", err)
		}

		// Commit resolution.
		m.commit.Store(false)
		_, err = m.eng.CreateRecord(ctx, mig)
		requireOutcomeUnknown(t, "Migrate(MaxUint32) 2", err)
		_, tailLSN, _, _ := m.eng.WALState()

		closeReq2 := record.MailboxClose{Mailbox: "mb2", ItemID: "close2"}
		err = commitAsyncAndWait(t, m, tailLSN, func(wctx context.Context) error {
			_, _, wErr := m.eng.CloseMailbox(wctx, id, closeReq2)
			return wErr
		})
		if !errors.Is(err, ErrChunkTooLarge) {
			t.Fatalf("CloseMailbox after commit err = %v, want ErrChunkTooLarge", err)
		}
	})
}

func TestUncommittedReturnFenceWakesWaiter(t *testing.T) {
	ctx := context.Background()
	m := newMarkerTestEngine(t, 9390)
	id := makeFenceTestRunID(9391)
	if _, err := m.eng.CreateRecord(ctx, makeFenceTestCreateState(id, "fence-wake")); err != nil {
		t.Fatalf("Create: %v", err)
	}
	if err := m.eng.SetPending(ctx, id, []string{"w1"}); err != nil {
		t.Fatalf("SetPending: %v", err)
	}

	m.commit.Store(false)
	requireOutcomeUnknown(t, "SetPending(nil)", m.eng.SetPending(ctx, id, nil))

	waitCtx, cancel := context.WithTimeout(ctx, 2*time.Second)
	defer cancel()
	done := make(chan error, 1)
	go func() {
		_, err := m.eng.RecordMailboxWait(waitCtx, id, record.MailboxWait{
			Mailbox:        "mb",
			WaitID:         "w1",
			RequirePending: true,
		})
		done <- err
	}()

	time.Sleep(20 * time.Millisecond)
	if _, _, _, err := m.eng.Fence(); err != nil {
		t.Fatalf("Fence: %v", err)
	}
	select {
	case err := <-done:
		if !errors.Is(err, ErrFenced) {
			t.Fatalf("blocked RecordMailboxWait after Fence err = %v, want ErrFenced", err)
		}
	case <-waitCtx.Done():
		t.Fatalf("blocked RecordMailboxWait did not wake on Fence")
	}
}

func TestUncommittedReturnReplayDoesNotDeadlock(t *testing.T) {
	ctx := context.Background()
	m := newMarkerTestEngine(t, 9400)
	id := makeFenceTestRunID(9401)
	if _, err := m.eng.CreateRecord(ctx, makeFenceTestCreateState(id, "replay-nodeadlock")); err != nil {
		t.Fatalf("Create: %v", err)
	}
	if err := m.eng.PutSubRecord(ctx, id, record.PutSubRecordReq{
		Record: record.SubRecord{Label: "l", Key: "k1", Status: 1, Payload: []byte("abc")},
	}); err != nil {
		t.Fatalf("PutSubRecord: %v", err)
	}
	if _, err := m.eng.RecordMailboxWait(ctx, id, record.MailboxWait{Mailbox: "mb", WaitID: "w1"}); err != nil {
		t.Fatalf("RecordMailboxWait: %v", err)
	}
	createLSN := m.eng.CommittedLSN()

	// Stage uncommitted mutations so replay on reopen exercises rc != nil with LSN > committedLSN.
	m.commit.Store(false)
	requireOutcomeUnknown(t, "DeleteMailboxWait", m.eng.DeleteMailboxWait(ctx, id, "mb", "w1"))
	requireOutcomeUnknown(t, "SetSubRecordStatus", m.eng.SetSubRecordStatus(ctx, id, "k1", 2, false))
	_, tailLSN, _, _ := m.eng.WALState()

	if err := m.eng.Close(); err != nil {
		t.Fatalf("Close: %v", err)
	}
	m.eng = m.open(t, true)
	m.eng.SetCommittedLSN(createLSN)
	m.eng.Unfence(1)

	// Replayed uncommitted tail must still block live early-return calls until committed.
	requireBlocksBeforeCommit(t, "TimeoutMailboxWait after uncommitted replay", func(wctx context.Context) error {
		_, err := m.eng.TimeoutMailboxWait(wctx, id, "mb", "w1", []byte(`"to"`))
		return err
	})
	var wake *record.MailboxWake
	err := commitAsyncAndWait(t, m, tailLSN, func(wctx context.Context) error {
		var wErr error
		wake, wErr = m.eng.TimeoutMailboxWait(wctx, id, "mb", "w1", []byte(`"to"`))
		return wErr
	})
	if err != nil || wake != nil {
		t.Fatalf("TimeoutMailboxWait after replayed tail commits: wake=%+v err=%v, want (nil, nil)", wake, err)
	}
}

func TestUncommittedReturnLocalWALSyncError(t *testing.T) {
	t.Run("sync_error_blocks_idempotent_retry_and_read", func(t *testing.T) {
		ctx := context.Background()
		clk := sim.NewSimClock(time.Unix(1_760_950_000, 0))
		walFS := sim.NewSimFS(sim.NewRand(9410))

		openLocal := func() *Engine {
			eng, err := New(
				WithClock(clk),
				WithShardID(1),
				WithArenaBytes(8<<20),
				WithMaxRuns(128),
				WithWALStore(walFS, wal.WithPerShardLSN(true), wal.WithSegmentBytes(64<<10)),
				WithKeyTTL(24*time.Hour),
			)
			if err != nil {
				t.Fatalf("New: %v", err)
			}
			return eng
		}

		eng := openLocal()
		if eng.commitWaitEnabled.Load() || eng.commitTrackingEnabled.Load() {
			_ = eng.Close()
			t.Fatalf("expected local WAL mode with commitWaitEnabled=false commitTrackingEnabled=false")
		}

		id := makeFenceTestRunID(9411)
		if _, err := eng.CreateRecord(ctx, makeFenceTestCreateState(id, "local-wal-sync-err")); err != nil {
			_ = eng.Close()
			t.Fatalf("CreateRecord: %v", err)
		}

		// Inject a WAL Fdatasync error so AppendItem(w1) stages to DRAM (InFlightLSN > committedLSN)
		// and fails durability with ErrMutationOutcomeUnknown wrapping wal.ErrWALHalted.
		walFS.InjectSyncError(sim.ErrInjectedIO, 1)
		_, err := engAppendItem(ctx, eng, id, "w1", []byte(`"v1"`), 0)
		if !errors.Is(err, ErrMutationOutcomeUnknown) || !errors.Is(err, wal.ErrWALHalted) {
			_ = eng.Close()
			t.Fatalf("AppendItem(w1) under sync error = %v, want ErrMutationOutcomeUnknown + wal.ErrWALHalted", err)
		}

		// Retry of AppendItem(w1) MUST NOT return ErrIdempotentItem from uncommitted DRAM
		// and MUST NOT hang forever on the halted WAL.
		retryCtx, cancel := context.WithTimeout(ctx, 2*time.Second)
		defer cancel()
		_, err = engAppendItem(retryCtx, eng, id, "w1", []byte(`"v1"`), 0)
		if errors.Is(err, record.ErrIdempotentItem) {
			_ = eng.Close()
			t.Fatalf("retry AppendItem(w1) falsely returned ErrIdempotentItem from uncommitted DRAM")
		}
		if !errors.Is(err, wal.ErrWALHalted) {
			_ = eng.Close()
			t.Fatalf("retry AppendItem(w1) = %v, want wal.ErrWALHalted", err)
		}

		// Reading the uncommitted slot must also fail with wal.ErrWALHalted rather than
		// exposing the un-synced w1 from DRAM.
		items, err := eng.LoadItemsByID(retryCtx, id, []string{"w1"})
		if !errors.Is(err, wal.ErrWALHalted) {
			_ = eng.Close()
			t.Fatalf("LoadItemsByID(w1) = (%v, %v), want wal.ErrWALHalted", items, err)
		}

		// Simulate crash + restart: w1 is gone on disk and retrying AppendItem(w1) succeeds.
		eng.AbandonAfterCrash()
		walFS.Crash(sim.PowerLossDropAll)
		walFS.ClearFaults()

		eng2 := openLocal()
		defer func() { _ = eng2.Close() }()

		gotAfterRestart, err := eng2.LoadItemsByID(ctx, id, []string{"w1"})
		if err != nil {
			t.Fatalf("LoadItemsByID after restart: %v", err)
		}
		if _, exists := gotAfterRestart["w1"]; exists {
			t.Fatalf("w1 survived crash despite failed WAL sync: %q", gotAfterRestart["w1"])
		}
		if _, err := engAppendItem(ctx, eng2, id, "w1", []byte(`"v1"`), 0); err != nil {
			t.Fatalf("AppendItem(w1) after restart: %v", err)
		}
	})

	t.Run("local_wal_delay_no_deadlock", func(t *testing.T) {
		ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
		defer cancel()
		walFS := sim.NewSimFS(sim.NewRand(9415))
		eng, err := New(
			WithShardID(1),
			WithArenaBytes(8<<20),
			WithMaxRuns(128),
			WithWALStore(walFS, wal.WithPerShardLSN(true), wal.WithWALDelay(2*time.Millisecond)),
			WithKeyTTL(24*time.Hour),
		)
		if err != nil {
			t.Fatalf("New: %v", err)
		}
		defer func() { _ = eng.Close() }()

		id := makeFenceTestRunID(9416)
		if _, err := eng.CreateRecord(ctx, makeFenceTestCreateState(id, "local-wal-delay")); err != nil {
			t.Fatalf("CreateRecord: %v", err)
		}
		if _, err := engAppendItem(ctx, eng, id, "w1", []byte(`"v1"`), 0); err != nil {
			t.Fatalf("AppendItem(w1): %v", err)
		}
		if _, err := engAppendItem(ctx, eng, id, "w1", []byte(`"v1"`), 0); !errors.Is(err, record.ErrIdempotentItem) {
			t.Fatalf("idempotent AppendItem(w1) = %v, want ErrIdempotentItem", err)
		}
		items, err := eng.LoadItemsByID(ctx, id, []string{"w1"})
		if err != nil || string(items["w1"]) != `"v1"` {
			t.Fatalf("LoadItemsByID(w1) = (%v, %v), want \"v1\"", items, err)
		}
	})

	t.Run("local_wal_fence_during_sync_unblocks_after_unfence", func(t *testing.T) {
		ctx := context.Background()
		gfs := newGatedSyncFS(sim.NewSimFS(sim.NewRand(9417)))
		eng, err := New(
			WithWALStore(gfs, wal.WithPerShardLSN(true), wal.WithSegmentBytes(256<<10)),
			WithWALDelay(0),
			WithArenaBytes(8<<20),
			WithMaxRuns(128),
			WithShardID(1),
			WithKeyTTL(24*time.Hour),
		)
		if err != nil {
			t.Fatalf("New: %v", err)
		}
		defer func() { _ = eng.Close() }()

		id := makeFenceTestRunID(9418)
		if _, err := eng.CreateRecord(ctx, makeFenceTestCreateState(id, "local-fence")); err != nil {
			t.Fatalf("CreateRecord: %v", err)
		}
		if eng.CommittedLSN() != 1 || eng.DurableLSN() != 1 {
			t.Fatalf("pre-fence watermarks: C=%d D=%d, want 1/1", eng.CommittedLSN(), eng.DurableLSN())
		}

		// Pause the next WAL Fdatasync so Fence() runs while WaitDurable is in flight.
		entered, release := gfs.armNextSync(nil)
		defer release()

		appendDone := make(chan error, 1)
		go func() {
			_, aErr := engAppendItem(ctx, eng, id, "w1", []byte(`"v1"`), 0)
			appendDone <- aErr
		}()

		select {
		case <-entered:
		case <-time.After(2 * time.Second):
			t.Fatal("timed out waiting for AppendItem WAL Fdatasync")
		}

		fenceDone := make(chan error, 1)
		go func() {
			_, _, _, fErr := eng.Fence()
			fenceDone <- fErr
		}()

		deadline := time.Now().Add(2 * time.Second)
		for !eng.IsFenced() {
			if time.Now().After(deadline) {
				t.Fatal("timed out waiting for Fence() to set fenced=true")
			}
			time.Sleep(time.Millisecond)
		}

		// Let Fdatasync succeed while fenced: WaitDurable succeeds (D=2),
		// finishWAL sees fenced=true and returns ErrMutationOutcomeUnknown(ErrFenced)
		// without advancing C past 1.
		release()

		select {
		case fErr := <-fenceDone:
			if fErr != nil {
				t.Fatalf("Fence: %v", fErr)
			}
		case <-time.After(2 * time.Second):
			t.Fatal("timed out waiting for Fence()")
		}
		select {
		case aErr := <-appendDone:
			if !errors.Is(aErr, ErrMutationOutcomeUnknown) || !errors.Is(aErr, ErrFenced) {
				t.Fatalf("AppendItem during fence = %v, want ErrMutationOutcomeUnknown + ErrFenced", aErr)
			}
		case <-time.After(2 * time.Second):
			t.Fatal("timed out waiting for AppendItem")
		}
		if eng.DurableLSN() != 2 || eng.CommittedLSN() != 1 {
			t.Fatalf("post-fence watermarks: C=%d D=%d, want C=1 D=2", eng.CommittedLSN(), eng.DurableLSN())
		}

		// Unfence must reconcile local-only committedLSN up to durableLSN (2)
		// so subsequent reads and duplicate retries unblock immediately.
		eng.Unfence(1)
		if eng.CommittedLSN() != 2 {
			t.Fatalf("post-unfence CommittedLSN = %d, want 2", eng.CommittedLSN())
		}

		readCtx, readCancel := context.WithTimeout(ctx, 200*time.Millisecond)
		defer readCancel()
		items, err := eng.LoadItemsByID(readCtx, id, []string{"w1"})
		if err != nil || string(items["w1"]) != `"v1"` {
			t.Fatalf("LoadItemsByID after Unfence = (%v, %v), want w1=\"v1\"", items, err)
		}

		retryCtx, retryCancel := context.WithTimeout(ctx, 200*time.Millisecond)
		defer retryCancel()
		if _, err := engAppendItem(retryCtx, eng, id, "w1", []byte(`"v1"`), 0); !errors.Is(err, record.ErrIdempotentItem) {
			t.Fatalf("duplicate retry after Unfence = %v, want ErrIdempotentItem", err)
		}
	})

	t.Run("replicated_commit_tracking_unfence_preserves_quorum", func(t *testing.T) {
		ctx := context.Background()
		m := newMarkerTestEngine(t, 9419)
		id := makeFenceTestRunID(9419)
		if _, err := m.eng.CreateRecord(ctx, makeFenceTestCreateState(id, "rep-fence")); err != nil {
			t.Fatalf("CreateRecord: %v", err)
		}
		// Stage an uncommitted write (D=2, C=1) on a commit-tracked engine.
		m.commit.Store(false)
		_, err := engAppendItem(ctx, m.eng, id, "w1", []byte(`"v1"`), 0)
		requireOutcomeUnknown(t, "AppendItem", err)
		if m.eng.DurableLSN() != 2 || m.eng.CommittedLSN() != 1 {
			t.Fatalf("before fence: C=%d D=%d, want C=1 D=2", m.eng.CommittedLSN(), m.eng.DurableLSN())
		}
		if _, _, _, err := m.eng.Fence(); err != nil {
			t.Fatalf("Fence: %v", err)
		}
		m.eng.Unfence(2)
		if m.eng.CommittedLSN() != 1 {
			t.Fatalf("replicated Unfence wrongly advanced CommittedLSN to %d, want 1", m.eng.CommittedLSN())
		}
	})

	t.Run("local_wal_halt_wakes_parked_commit_waiter", func(t *testing.T) {
		ctx := context.Background()
		gfs := newGatedSyncFS(sim.NewSimFS(sim.NewRand(9422)))
		eng, err := New(
			WithWALStore(gfs, wal.WithPerShardLSN(true), wal.WithSegmentBytes(256<<10)),
			WithWALDelay(0),
			WithArenaBytes(8<<20),
			WithMaxRuns(128),
			WithShardID(1),
			WithKeyTTL(24*time.Hour),
		)
		if err != nil {
			t.Fatalf("New: %v", err)
		}
		defer func() { _ = eng.Close() }()

		id := makeFenceTestRunID(9423)
		if _, err := eng.CreateRecord(ctx, makeFenceTestCreateState(id, "local-halt-wake")); err != nil {
			t.Fatalf("CreateRecord: %v", err)
		}

		// Gate the next Fdatasync and make it fail when released, halting the WAL.
		entered, release := gfs.armNextSync(sim.ErrInjectedIO)
		defer release()

		appendDone := make(chan error, 1)
		go func() {
			_, aErr := engAppendItem(ctx, eng, id, "w1", []byte(`"v1"`), 0)
			appendDone <- aErr
		}()

		select {
		case <-entered:
		case <-time.After(2 * time.Second):
			t.Fatal("timed out waiting for AppendItem WAL Fdatasync")
		}

		// Park a reader on waitCommittedLSN BEFORE the WAL halts so it blocks on
		// commitWaitCh and depends on finishWAL's broadcastCommitWaiters().
		readCtx, readCancel := context.WithTimeout(ctx, 2*time.Second)
		defer readCancel()
		readDone := make(chan error, 1)
		go func() {
			_, rErr := eng.LoadItemsByID(readCtx, id, []string{"w1"})
			readDone <- rErr
		}()

		parkDeadline := time.Now().Add(2 * time.Second)
		for {
			eng.commitWaitMu.Lock()
			parked := eng.commitWaitCh != nil
			eng.commitWaitMu.Unlock()
			if parked {
				break
			}
			select {
			case rErr := <-readDone:
				t.Fatalf("reader returned early (%v) before WAL sync failed", rErr)
			default:
			}
			if time.Now().After(parkDeadline) {
				t.Fatal("timed out waiting for reader to park in waitCommittedLSN")
			}
			time.Sleep(time.Millisecond)
		}

		// Fail the gated sync: finishWAL must broadcastCommitWaiters() and wake
		// the parked reader immediately with wal.ErrWALHalted.
		release()

		select {
		case aErr := <-appendDone:
			if !errors.Is(aErr, ErrMutationOutcomeUnknown) || !errors.Is(aErr, wal.ErrWALHalted) {
				t.Fatalf("AppendItem err = %v, want ErrMutationOutcomeUnknown + wal.ErrWALHalted", aErr)
			}
		case <-time.After(2 * time.Second):
			t.Fatal("timed out waiting for AppendItem after WAL halt")
		}

		select {
		case rErr := <-readDone:
			if !errors.Is(rErr, wal.ErrWALHalted) {
				t.Fatalf("parked reader woke with %v, want wal.ErrWALHalted", rErr)
			}
		case <-time.After(500 * time.Millisecond):
			t.Fatal("parked commit waiter did not wake after local WAL halt (missing broadcastCommitWaiters?)")
		}
	})
}

// TestWALHaltWakesCommitWaiterFromObserverPaths parks a reader on an
// uncommitted LSN and then halts the WAL inside a MutationObserver.  the
// reader must wake with wal.ErrWALHalted on each observer path, and it must
// not wait for the observer to return or for its own context deadline.
func TestWALHaltWakesCommitWaiterFromObserverPaths(t *testing.T) {
	type observerMode int
	const (
		// the observer halts the WAL with FlushSync and returns an error.  it
		// never calls waitWAL.
		modeObserverError observerMode = iota
		// the observer calls waitWAL, which fails, and returns only after the
		// test sees the reader wake.
		modeWaitLocalError
	)
	for _, tc := range []struct {
		name string
		mode observerMode
	}{
		{
			name: "observer_error",
			mode: modeObserverError,
		},
		{
			name: "wait_local_error",
			mode: modeWaitLocalError,
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			ctx := context.Background()
			gfs := newGatedSyncFS(sim.NewSimFS(sim.NewRand(9431 + uint64(tc.mode))))
			var (
				eng         *Engine
				armed       sync.Mutex
				halt        bool
				waitDone    = make(chan error, 1)
				observerEnd = make(chan struct{})
				endOnce     sync.Once
			)
			// endObserver lets a blocked observer return.  the deferred call
			// runs before eng.Close, which waits for the append in the observer.
			endObserver := func() {
				endOnce.Do(func() { close(observerEnd) })
			}
			obs := func(rec wal.Record, waitWAL func() error) error {
				armed.Lock()
				h := halt
				armed.Unlock()
				if !h {
					if err := waitWAL(); err != nil {
						return err
					}
					eng.SetCommittedLSN(rec.LSN)
					return nil
				}
				if tc.mode == modeObserverError {
					if err := eng.wal.FlushSync(); err == nil {
						return errors.New("FlushSync returned nil after an injected sync error")
					}
					return errors.New("replication failed after the WAL halted")
				}
				werr := waitWAL()
				waitDone <- werr
				<-observerEnd
				return werr
			}
			var err error
			eng, err = New(
				WithWALStore(gfs, wal.WithPerShardLSN(true), wal.WithSegmentBytes(256<<10)),
				WithWALDelay(0),
				WithArenaBytes(8<<20),
				WithMaxRuns(128),
				WithShardID(1),
				WithKeyTTL(24*time.Hour),
				WithMutationObserver(obs),
			)
			if err != nil {
				t.Fatalf("New: %v", err)
			}
			defer func() { _ = eng.Close() }()
			defer endObserver()

			id := makeFenceTestRunID(9432 + uint64(tc.mode))
			if _, err := eng.CreateRecord(ctx, makeFenceTestCreateState(id, "observer-halt-wake")); err != nil {
				t.Fatalf("CreateRecord: %v", err)
			}

			entered, release := gfs.armNextSync(sim.ErrInjectedIO)
			defer release()
			armed.Lock()
			halt = true
			armed.Unlock()

			appendDone := make(chan error, 1)
			go func() {
				_, aErr := engAppendItem(ctx, eng, id, "w1", []byte(`"v1"`), 0)
				appendDone <- aErr
			}()
			select {
			case <-entered:
			case <-time.After(5 * time.Second):
				t.Fatal("timed out waiting for the WAL Fdatasync of the append")
			}

			readCtx, readCancel := context.WithTimeout(ctx, 5*time.Second)
			defer readCancel()
			readDone := make(chan error, 1)
			go func() {
				_, rErr := eng.LoadItemsByID(readCtx, id, []string{"w1"})
				readDone <- rErr
			}()
			parkDeadline := time.Now().Add(5 * time.Second)
			for {
				eng.commitWaitMu.Lock()
				parked := eng.commitWaitCh != nil
				eng.commitWaitMu.Unlock()
				if parked {
					break
				}
				select {
				case rErr := <-readDone:
					t.Fatalf("reader returned (%v) before the WAL halted", rErr)
				default:
				}
				if time.Now().After(parkDeadline) {
					t.Fatal("timed out waiting for the reader to park in waitCommittedLSN")
				}
				time.Sleep(time.Millisecond)
			}

			release()

			if tc.mode == modeWaitLocalError {
				select {
				case werr := <-waitDone:
					if !errors.Is(werr, wal.ErrWALHalted) {
						t.Fatalf("waitWAL err = %v, want wal.ErrWALHalted", werr)
					}
				case <-time.After(5 * time.Second):
					t.Fatal("timed out waiting for waitWAL to fail")
				}
			}
			select {
			case rErr := <-readDone:
				if !errors.Is(rErr, wal.ErrWALHalted) {
					t.Fatalf("parked reader woke with %v, want wal.ErrWALHalted", rErr)
				}
			case <-time.After(time.Second):
				t.Fatal("parked commit waiter did not wake after the WAL halted")
			}
			endObserver()

			select {
			case aErr := <-appendDone:
				if !errors.Is(aErr, ErrMutationOutcomeUnknown) {
					t.Fatalf("AppendItem err = %v, want ErrMutationOutcomeUnknown", aErr)
				}
			case <-time.After(5 * time.Second):
				t.Fatal("timed out waiting for AppendItem after the WAL halted")
			}
		})
	}
}

type gatedSyncFS struct {
	sys.FileStore
	mu      sync.Mutex
	armed   bool
	entered chan struct{}
	release chan struct{}
	failErr error
}

func newGatedSyncFS(inner sys.FileStore) *gatedSyncFS {
	return &gatedSyncFS{FileStore: inner}
}

func (g *gatedSyncFS) armNextSync(failErr error) (entered <-chan struct{}, release func()) {
	ent := make(chan struct{})
	rel := make(chan struct{})
	g.mu.Lock()
	g.armed = true
	g.entered = ent
	g.release = rel
	g.failErr = failErr
	g.mu.Unlock()
	var once sync.Once
	return ent, func() { once.Do(func() { close(rel) }) }
}

func (g *gatedSyncFS) Open(name string) (sys.File, error) {
	f, err := g.FileStore.Open(name)
	if err != nil {
		return nil, err
	}
	return &gatedSyncFile{File: f, fs: g}, nil
}

type gatedSyncFile struct {
	sys.File
	fs *gatedSyncFS
}

func (f *gatedSyncFile) Fdatasync() error {
	f.fs.mu.Lock()
	armed := f.fs.armed
	var entered, release chan struct{}
	var failErr error
	if armed {
		f.fs.armed = false
		entered = f.fs.entered
		release = f.fs.release
		failErr = f.fs.failErr
	}
	f.fs.mu.Unlock()

	if armed {
		close(entered)
		<-release
		if failErr != nil {
			return failErr
		}
	}
	return f.File.Fdatasync()
}

func TestUncommittedReturnPutSubRecordUint16Cap(t *testing.T) {
	ctx := context.Background()
	m := newMarkerTestEngine(t, 9420)
	id := makeFenceTestRunID(9421)
	cs := makeFenceTestCreateState(id, "put-sub-uint16-cap")
	if _, err := m.eng.CreateRecord(ctx, cs); err != nil {
		t.Fatalf("Create: %v", err)
	}
	term, committed, _, hash := m.eng.WALState()

	fullSubs := make([]record.SubRecord, math.MaxUint16)
	for i := range fullSubs {
		fullSubs[i] = record.SubRecord{
			Label:  "l",
			Key:    strconv.Itoa(i),
			Status: 1,
		}
	}

	// Stage an uncommitted ReplaceIfExists CreateRecord filling all 65535 sub-record slots.
	m.commit.Store(false)
	mig := cs
	mig.ReplaceIfExists = true
	mig.SubRecords = fullSubs
	_, err := m.eng.CreateRecord(ctx, mig)
	requireOutcomeUnknown(t, "Migrate(65535 sub-records)", err)

	extraReq := record.PutSubRecordReq{
		Record: record.SubRecord{
			Label:  "l",
			Key:    "overflow-extra",
			Status: 1,
		},
	}
	requireBlocksBeforeCommit(t, "PutSubRecord(>65535 uint16 cap)", func(wctx context.Context) error {
		return m.eng.PutSubRecord(wctx, id, extraReq)
	})

	// Rollback restores 0 sub-records, so PutSubRecord succeeds.
	m.rollBackTo(t, term, committed, hash)
	if err := m.eng.PutSubRecord(ctx, id, extraReq); err != nil {
		t.Fatalf("PutSubRecord after rollback: %v", err)
	}

	// Commit resolution: re-stage the 65535 sub-record replacement, commit it,
	// and verify PutSubRecord returns the uint16 capacity error after commit.
	m.commit.Store(false)
	_, err = m.eng.CreateRecord(ctx, mig)
	requireOutcomeUnknown(t, "Migrate(65535 sub-records) 2", err)
	_, tailLSN, _, _ := m.eng.WALState()

	err = commitAsyncAndWait(t, m, tailLSN, func(wctx context.Context) error {
		return m.eng.PutSubRecord(wctx, id, extraReq)
	})
	if err == nil || !strings.Contains(err.Error(), "exceeds uint16") {
		t.Fatalf("PutSubRecord after commit err = %v, want error containing %q", err, "exceeds uint16")
	}
}

func TestUncommittedReturnCreateRecordHotDuplicate(t *testing.T) {
	t.Run("uncommitted_new_hot_create", func(t *testing.T) {
		ctx := context.Background()
		m := newMarkerTestEngine(t, 9430)
		term, committed, _, hash := m.eng.WALState()

		id := makeFenceTestRunID(9431)
		cs1 := makeFenceTestCreateState(id, "create-hot-dup-1")
		cs1.Meta.AuxVersion = 11

		// Stage an uncommitted pure-hot CreateRecord.
		m.commit.Store(false)
		_, err := m.eng.CreateRecord(ctx, cs1)
		requireOutcomeUnknown(t, "CreateRecord(first hot)", err)

		// Verify the slot is pure TierHot (so CreateRecord takes the hot branch, not loadStateSectionsUnlocked).
		if ent, found := m.eng.index.Lookup(id); !found || ent.TierState() != TierHot {
			t.Fatalf("expected TierHot entry for %s, got found=%v tier=%v", id, found, ent.TierState())
		}

		// Duplicate CreateRecord on the pure-hot uncommitted slot MUST block before commit.
		cs2 := makeFenceTestCreateState(id, "create-hot-dup-2")
		cs2.Meta.AuxVersion = 22
		requireBlocksBeforeCommit(t, "CreateRecord(pure-hot duplicate)", func(wctx context.Context) error {
			sec, wErr := m.eng.CreateRecord(wctx, cs2)
			if !errors.Is(wErr, context.DeadlineExceeded) {
				t.Errorf("CreateRecord returned sec.Meta.AuxVersion=%d err=%v before commit", sec.Meta.AuxVersion, wErr)
			}
			return wErr
		})

		// After rollback the run does not exist, so cs2 succeeds and creates the run.
		m.rollBackTo(t, term, committed, hash)
		sec, err := m.eng.CreateRecord(ctx, cs2)
		if err != nil {
			t.Fatalf("CreateRecord(cs2) after rollback: %v", err)
		}
		if sec.Meta.AuxVersion != 22 {
			t.Fatalf("CreateRecord(cs2) AuxVersion = %d, want 22", sec.Meta.AuxVersion)
		}
	})

	t.Run("uncommitted_hot_update_before_dup_create", func(t *testing.T) {
		ctx := context.Background()
		m := newMarkerTestEngine(t, 9440)
		id := makeFenceTestRunID(9441)
		cs := makeFenceTestCreateState(id, "create-hot-upd")
		if _, err := m.eng.CreateRecord(ctx, cs); err != nil {
			t.Fatalf("Create: %v", err)
		}

		// Never flush to cold; verify pure TierHot.
		if ent, found := m.eng.index.Lookup(id); !found || ent.TierState() != TierHot {
			t.Fatalf("expected TierHot entry for %s, got found=%v tier=%v", id, found, ent.TierState())
		}

		// Stage an uncommitted hot UpdateRecordMeta bumping AuxVersion to 77.
		m.commit.Store(false)
		requireOutcomeUnknown(t, "UpdateRecordMeta(77)", m.eng.UpdateRecordMeta(ctx, id, testMetaPatch(77, time.Unix(1_700_000_000, 0).UTC(), false, false)))
		_, tailLSN, _, _ := m.eng.WALState()

		// Duplicate CreateRecord must block rather than leak uncommitted AuxVersion=77.
		requireBlocksBeforeCommit(t, "CreateRecord(pure-hot dup after uncommitted meta)", func(wctx context.Context) error {
			sec, wErr := m.eng.CreateRecord(wctx, cs)
			if !errors.Is(wErr, context.DeadlineExceeded) {
				t.Errorf("CreateRecord leaked sec.Meta.AuxVersion=%d err=%v before commit", sec.Meta.AuxVersion, wErr)
			}
			return wErr
		})

		// Once committed, CreateRecord returns ErrAlreadyExists with committed AuxVersion=77.
		var gotSec record.RecordSections
		err := commitAsyncAndWait(t, m, tailLSN, func(wctx context.Context) error {
			var wErr error
			gotSec, wErr = m.eng.CreateRecord(wctx, cs)
			return wErr
		})
		if !errors.Is(err, record.ErrAlreadyExists) {
			t.Fatalf("CreateRecord after commit err = %v, want ErrAlreadyExists", err)
		}
		if gotSec.Meta.AuxVersion != 77 {
			t.Fatalf("CreateRecord after commit AuxVersion = %d, want 77", gotSec.Meta.AuxVersion)
		}
	})
}
