package statestore

import (
	"bytes"
	"encoding/json"
	"fmt"

	"github.com/inngest/inngest/pkg/enums"
	"github.com/inngest/inngest/pkg/execution/state"
	statev2 "github.com/inngest/inngest/pkg/execution/state/v2"
	rootstatestore "github.com/inngest/inngest/pkg/statestore"
)

// --- SubRecord <-> Defer mapping ---
//
// Inngest's deferred-run entries (statev2.Defer and statev2.DeferMeta) map onto
// pkg/statestore's generic SubRecord primitive as follows:
//
//   - SubRecord.Key     <-> Defer.HashedID (unique per run, checked first for idempotency)
//   - SubRecord.Label   <-> Defer.FnSlug
//   - SubRecord.Status  <-> uint8(Defer.ScheduleStatus)
//   - SubRecord.Meta    <-> Defer.Meta (small inline control metadata, preserved on abort)
//   - SubRecord.Payload <-> Defer.Input (large user payload stored in its own slab chain)
//
// Limits and domain transitions live exclusively in this adapter:
//   - SaveDefer sets MaxCount=consts.MaxDefersPerRun,
//     MaxAggPayload=consts.MaxDeferInputAggregateSize,
//     OverflowStatus=uint8(enums.DeferStatusRejected), and RejectOnOverflow=true.
//   - SaveRejectedDefer calls PutSubRecord with Status=uint8(enums.DeferStatusRejected),
//     empty Meta/Payload, and MaxCount=consts.MaxDefersPerRun.
//   - SetDeferStatus sets dropPayload=(status == enums.DeferStatusAborted) so
//     aborted defers immediately reclaim their Input slab chain and aggregate
//     byte budget while keeping Meta intact.

func deferToSubRecord(d statev2.Defer) rootstatestore.SubRecord {
	var meta, payload []byte
	if len(d.Meta) > 0 {
		meta = []byte(d.Meta)
	}
	if len(d.Input) > 0 {
		payload = []byte(d.Input)
	}
	return rootstatestore.SubRecord{
		Key:     d.HashedID,
		Label:   d.FnSlug,
		Status:  uint8(d.ScheduleStatus),
		Meta:    meta,
		Payload: payload,
	}
}

func subRecordToDefer(sr rootstatestore.SubRecord) statev2.Defer {
	var input, meta json.RawMessage
	if len(sr.Payload) > 0 {
		input = json.RawMessage(sr.Payload)
	}
	if len(sr.Meta) > 0 {
		meta = json.RawMessage(sr.Meta)
	}
	return statev2.Defer{
		FnSlug:         sr.Label,
		HashedID:       sr.Key,
		ScheduleStatus: enums.DeferStatus(sr.Status),
		Input:          input,
		Meta:           meta,
	}
}

func subRecordMetaToDeferMeta(sm rootstatestore.SubRecordMeta) statev2.DeferMeta {
	var meta json.RawMessage
	if sm.HasMeta && len(sm.Meta) > 0 {
		meta = json.RawMessage(sm.Meta)
	}
	return statev2.DeferMeta{
		FnSlug:         sm.Label,
		HashedID:       sm.Key,
		ScheduleStatus: enums.DeferStatus(sm.Status),
		Meta:           meta,
	}
}

func defersMapToSubRecords(defers map[string]statev2.Defer) []rootstatestore.SubRecord {
	if len(defers) == 0 {
		return nil
	}
	out := make([]rootstatestore.SubRecord, 0, len(defers))
	for k, d := range defers {
		sr := deferToSubRecord(d)
		if sr.Key == "" {
			sr.Key = k
		}
		out = append(out, sr)
	}
	return out
}

// --- Mailbox <-> Inbox mapping ---
//
// Inngest's execution inbox primitives (statev2.InboxMessage, InboxWait,
// InboxClose, InboxWake, InboxWaitSet) map onto pkg/statestore's byte-opaque
// Mailbox primitive as follows:
//
//   - InboxMessage -> MailboxAppendReq: ItemTag is extracted from the JSON
//     "inngest/inbox" property by extractInboxTag below so pkg/statestore never
//     parses JSON payloads. Regular step writes (SaveStep, Create, Migrate)
//     also pass extracted ItemTags so any inbox-tagged step on the stack is
//     discoverable by mailbox scans in O(1).
//   - InboxWait -> MailboxWait: structural fields used by storage (Inbox ->
//     Mailbox, ID -> WaitID, Seen -> SeenItemID, Batch -> MailboxBatch, and
//     ParallelCoalesceKey != "" -> RequirePending) are passed explicitly, while
//     executor-only wake fields (Timer, Incoming, GroupID, MaxAttempts,
//     ParallelMode, ParallelCoalesceKey) are JSON-encoded into MailboxWait.Meta
//     and echoed back verbatim on wakes and loads.
//   - InboxClose -> MailboxClose (Inbox -> Mailbox, StepID -> ItemID).
//   - InboxWake <-> MailboxWake (MessageStep <-> ItemID, plus Wait/TimedOut/
//     Closed/HasPending/Ended).

var (
	inboxWordMarker     = []byte("inbox")
	unicodeEscapeMarker = []byte(`\u`)
)

// extractInboxTag inspects raw step/message JSON bytes and returns the string
// value of the top-level "inngest/inbox" key, or "" if absent or non-string.
// A fast byte scan avoids JSON unmarshaling for non-inbox payloads while
// preserving JSON-escaped keys such as "inngest\/inbox" or "\u002f".
func extractInboxTag(raw []byte) string {
	if len(raw) == 0 {
		return ""
	}
	if !bytes.Contains(raw, inboxWordMarker) && !bytes.Contains(raw, unicodeEscapeMarker) {
		return ""
	}
	var obj map[string]json.RawMessage
	if err := json.Unmarshal(raw, &obj); err != nil {
		return ""
	}
	v, ok := obj["inngest/inbox"]
	if !ok {
		return ""
	}
	var s string
	if err := json.Unmarshal(v, &s); err != nil {
		return ""
	}
	return s
}

func extractCreateItemTags(steps []state.MemoizedStep) map[string]string {
	if len(steps) == 0 {
		return nil
	}
	var out map[string]string
	for _, st := range steps {
		var raw []byte
		switch v := st.Data.(type) {
		case json.RawMessage:
			raw = v
		case []byte:
			raw = v
		default:
			if v != nil {
				raw, _ = json.Marshal(v)
			}
		}
		if tag := extractInboxTag(raw); tag != "" {
			if out == nil {
				out = make(map[string]string)
			}
			out[st.ID] = tag
		}
	}
	return out
}

func extractStepMapItemTags(steps map[string]json.RawMessage) map[string]string {
	if len(steps) == 0 {
		return nil
	}
	var out map[string]string
	for sid, raw := range steps {
		if tag := extractInboxTag(raw); tag != "" {
			if out == nil {
				out = make(map[string]string)
			}
			out[sid] = tag
		}
	}
	return out
}

type inboxWaitMeta struct {
	Timer               bool   `json:"t,omitempty"`
	Incoming            string `json:"inc,omitempty"`
	GroupID             string `json:"gid,omitempty"`
	MaxAttempts         *int   `json:"ma,omitempty"`
	ParallelMode        int    `json:"pm,omitempty"`
	ParallelCoalesceKey string `json:"pck,omitempty"`
}

func inboxWaitToMailboxWait(w statev2.InboxWait) (rootstatestore.MailboxWait, error) {
	var meta []byte
	if w.Timer || w.Incoming != "" || w.GroupID != "" || w.MaxAttempts != nil || w.ParallelMode != 0 || w.ParallelCoalesceKey != "" {
		var err error
		meta, err = json.Marshal(inboxWaitMeta{
			Timer:               w.Timer,
			Incoming:            w.Incoming,
			GroupID:             w.GroupID,
			MaxAttempts:         w.MaxAttempts,
			ParallelMode:        int(w.ParallelMode),
			ParallelCoalesceKey: w.ParallelCoalesceKey,
		})
		if err != nil {
			return rootstatestore.MailboxWait{}, fmt.Errorf("statestore: marshal inbox wait meta: %w", err)
		}
	}
	var batch *rootstatestore.MailboxBatch
	if w.Batch != nil {
		b := &rootstatestore.MailboxBatch{
			Drain:  w.Batch.Drain,
			Unread: w.Batch.Unread,
		}
		if w.Batch.Max != nil {
			v := *w.Batch.Max
			b.Max = &v
		}
		batch = b
	}
	return rootstatestore.MailboxWait{
		Mailbox:        w.Inbox,
		WaitID:         w.ID,
		SeenItemID:     w.Seen,
		RequirePending: w.ParallelCoalesceKey != "",
		Batch:          batch,
		Meta:           meta,
	}, nil
}

func mailboxWaitToInboxWait(mw rootstatestore.MailboxWait) (statev2.InboxWait, error) {
	w := statev2.InboxWait{
		ID:    mw.WaitID,
		Inbox: mw.Mailbox,
		Seen:  mw.SeenItemID,
	}
	if mw.Batch != nil {
		b := &statev2.InboxBatch{
			Drain:  mw.Batch.Drain,
			Unread: mw.Batch.Unread,
		}
		if mw.Batch.Max != nil {
			v := *mw.Batch.Max
			b.Max = &v
		}
		w.Batch = b
	}
	if len(mw.Meta) > 0 {
		var m inboxWaitMeta
		if err := json.Unmarshal(mw.Meta, &m); err != nil {
			return statev2.InboxWait{}, fmt.Errorf("statestore: unmarshal inbox wait meta: %w", err)
		}
		w.Timer = m.Timer
		w.Incoming = m.Incoming
		w.GroupID = m.GroupID
		w.MaxAttempts = m.MaxAttempts
		w.ParallelMode = enums.ParallelMode(m.ParallelMode)
		w.ParallelCoalesceKey = m.ParallelCoalesceKey
	}
	return w, nil
}

func mailboxWakeToInboxWake(wake *rootstatestore.MailboxWake) (*statev2.InboxWake, error) {
	if wake == nil {
		return nil, nil
	}
	w, err := mailboxWaitToInboxWait(wake.Wait)
	if err != nil {
		return nil, err
	}
	return &statev2.InboxWake{
		Wait:        w,
		MessageStep: wake.ItemID,
		TimedOut:    wake.TimedOut,
		Closed:      wake.Closed,
		HasPending:  wake.HasPending,
		Ended:       wake.Ended,
	}, nil
}

func inboxWaitSetToMailboxWaitSet(ws statev2.InboxWaitSet) (rootstatestore.MailboxWaitSet, error) {
	var out rootstatestore.MailboxWaitSet
	if len(ws.Waits) > 0 {
		out.Waits = make([]rootstatestore.MailboxWait, len(ws.Waits))
		for i, w := range ws.Waits {
			mw, err := inboxWaitToMailboxWait(w)
			if err != nil {
				return rootstatestore.MailboxWaitSet{}, err
			}
			out.Waits[i] = mw
		}
	}
	if len(ws.Closed) > 0 {
		out.Closed = append([]string(nil), ws.Closed...)
	}
	if len(ws.Answered) > 0 {
		out.Answered = make([]rootstatestore.MailboxAnswer, len(ws.Answered))
		for i, a := range ws.Answered {
			out.Answered[i] = rootstatestore.MailboxAnswer{
				Mailbox: a.Inbox,
				WaitID:  a.WaitID,
				ItemID:  a.MessageStep,
			}
		}
	}
	return out, nil
}

func mailboxWaitSetToInboxWaitSet(ws rootstatestore.MailboxWaitSet) (statev2.InboxWaitSet, error) {
	var out statev2.InboxWaitSet
	if len(ws.Waits) > 0 {
		out.Waits = make([]statev2.InboxWait, len(ws.Waits))
		for i, mw := range ws.Waits {
			w, err := mailboxWaitToInboxWait(mw)
			if err != nil {
				return statev2.InboxWaitSet{}, err
			}
			out.Waits[i] = w
		}
	}
	if len(ws.Closed) > 0 {
		out.Closed = append([]string(nil), ws.Closed...)
	}
	if len(ws.Answered) > 0 {
		out.Answered = make([]statev2.InboxAnswer, len(ws.Answered))
		for i, a := range ws.Answered {
			out.Answered[i] = statev2.InboxAnswer{
				Inbox:       a.Mailbox,
				WaitID:      a.WaitID,
				MessageStep: a.ItemID,
			}
		}
	}
	return out, nil
}
