package engine

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"sort"
	"time"

	"github.com/google/uuid"
	"github.com/inngest/inngest/pkg/experimental/statestore"
	"github.com/inngest/inngest/pkg/experimental/statestore/record"
	"github.com/oklog/ulid/v2"
)

const (
	testDefaultKeyTTL     = 24 * time.Hour
	testAuxVersionUnknown = int64(-1)
	testMaxSubRecords     = 20
	testMaxAggPayload     = 4 * 1024 * 1024

	testSubStatusPending   uint8 = 0
	testSubStatusAfterRun  uint8 = 1
	testSubStatusScheduled uint8 = 2
	testSubStatusAborted   uint8 = 3
	testSubStatusRejected  uint8 = 4

	testMetaFlagForcePlan uint8 = 1 << 0
	testMetaFlagHasAI     uint8 = 1 << 1
)

func testKey128Explicit(acct uuid.UUID, key string) record.Key128 {
	return record.Key128(digestExplicitKey(auxDomainIdemExplicit, acct, key))
}

func testKey128Implicit(acct, fn uuid.UUID, id ulid.ULID) record.Key128 {
	return record.Key128(digestImplicitKey(auxDomainIdemImplicit, acct, fn, id))
}

func testKeysGeneric(id ulid.ULID, acct, fn uuid.UUID, key string) record.RecordKeys {
	if key != "" {
		return record.RecordKeys{
			LocalKeys: []record.Key128{testKey128Explicit(acct, key)},
			GlobalKey: &record.GlobalKeyRef{
				Namespace: acct.String(),
				Key:       key,
			},
		}
	}
	return record.RecordKeys{
		LocalKeys: []record.Key128{testKey128Implicit(acct, fn, id)},
	}
}

func testSimpleKeys(id ulid.ULID, key string) record.RecordKeys {
	return testKeysGeneric(id, uuid.Nil, uuid.Nil, key)
}

func testSimpleCreateReq(id ulid.ULID, key string, events ...[]byte) record.CreateRecordReq {
	if len(events) == 0 {
		events = [][]byte{[]byte(`{"name":"test/evt"}`)}
	}
	return record.CreateRecordReq{
		ID: id,
		Meta: record.RecordMeta{
			ID:         id,
			AuxVersion: testAuxVersionUnknown,
		},
		Events: events,
		Keys:   testSimpleKeys(id, key),
	}
}

func testCreateReqFor(id ulid.ULID, acct, fn uuid.UUID, key string, events ...[]byte) record.CreateRecordReq {
	if len(events) == 0 {
		events = [][]byte{[]byte(`{"name":"test/evt"}`)}
	}
	return record.CreateRecordReq{
		ID: id,
		Meta: record.RecordMeta{
			ID:         id,
			AuxVersion: testAuxVersionUnknown,
		},
		Events: events,
		Keys:   testKeysGeneric(id, acct, fn, key),
	}
}

func testMetaPatch(auxVer int64, startedAt time.Time, forcePlan, hasAI bool) record.MetaPatch {
	p := record.MetaPatch{
		AuxVersion:    &auxVer,
		UserFlagsMask: testMetaFlagForcePlan,
	}
	if forcePlan {
		p.UserFlagsVal |= testMetaFlagForcePlan
	}
	if hasAI {
		p.UserFlagsMask |= testMetaFlagHasAI
		p.UserFlagsVal |= testMetaFlagHasAI
	}
	if !startedAt.IsZero() {
		ms := startedAt.UTC().UnixMilli()
		p.StartedAtMS = &ms
	}
	return p
}

func testExtractTag(raw []byte) string {
	if len(raw) == 0 || (!bytes.Contains(raw, []byte("inbox")) && !bytes.Contains(raw, []byte(`\u`))) {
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

func engAppendItem(ctx context.Context, eng *Engine, id ulid.ULID, itemID string, data []byte, metaSizeDelta int64) (bool, error) {
	res, err := eng.AppendItem(ctx, record.AppendItemReq{
		ID:            id,
		ItemID:        itemID,
		Data:          data,
		Tag:           testExtractTag(data),
		MetaSizeDelta: metaSizeDelta,
	})
	return res.HasPending, err
}

func engLoadMeta(ctx context.Context, eng *Engine, id ulid.ULID) (record.RecordMeta, []string, error) {
	sec, err := eng.LoadSections(ctx, id, record.SectionMeta|record.SectionOrder)
	if err != nil {
		return record.RecordMeta{}, nil, err
	}
	order := sec.Order
	if order == nil {
		order = []string{}
	}
	return sec.Meta, order, nil
}

func engLoadAll(ctx context.Context, eng *Engine, id ulid.ULID) (record.RecordSections, error) {
	return eng.LoadSections(ctx, id, record.SectionMeta|record.SectionEvents|record.SectionItems|record.SectionOrder)
}

func engLoadItems(ctx context.Context, eng *Engine, id ulid.ULID) (map[string][]byte, error) {
	sec, err := eng.LoadSections(ctx, id, record.SectionItems)
	if errors.Is(err, statestore.ErrNotFound) {
		return map[string][]byte{}, nil
	}
	if err != nil {
		return nil, err
	}
	if sec.Items == nil {
		return map[string][]byte{}, nil
	}
	return sec.Items, nil
}

func engLoadEvents(ctx context.Context, eng *Engine, id ulid.ULID) ([][]byte, error) {
	sec, err := eng.LoadSections(ctx, id, record.SectionEvents)
	if err != nil {
		return nil, err
	}
	return sec.Events, nil
}

func engLoadOrder(ctx context.Context, eng *Engine, id ulid.ULID) ([]string, error) {
	sec, err := eng.LoadSections(ctx, id, record.SectionOrder)
	if errors.Is(err, statestore.ErrNotFound) {
		return []string{}, nil
	}
	if err != nil {
		return nil, err
	}
	if sec.Order == nil {
		return []string{}, nil
	}
	return sec.Order, nil
}

func engLoadPending(ctx context.Context, eng *Engine, id ulid.ULID) ([]string, error) {
	sec, err := eng.LoadSections(ctx, id, record.SectionPending)
	if errors.Is(err, statestore.ErrNotFound) {
		return []string{}, nil
	}
	if err != nil {
		return nil, err
	}
	if sec.Pending == nil {
		return []string{}, nil
	}
	return sec.Pending, nil
}

func engLoadSubRecords(ctx context.Context, eng *Engine, id ulid.ULID) (map[string]record.SubRecord, error) {
	sec, err := eng.LoadSections(ctx, id, record.SectionSubRecords)
	if errors.Is(err, statestore.ErrNotFound) {
		return map[string]record.SubRecord{}, nil
	}
	if err != nil {
		return nil, err
	}
	out := make(map[string]record.SubRecord, len(sec.SubRecords))
	for _, sr := range sec.SubRecords {
		out[sr.Key] = sr
	}
	return out, nil
}

func engLoadMailboxWaits(ctx context.Context, eng *Engine, id ulid.ULID) (record.MailboxWaitSet, error) {
	sec, err := eng.LoadSections(ctx, id, record.SectionMailboxWaits)
	if errors.Is(err, statestore.ErrNotFound) {
		return record.MailboxWaitSet{}, nil
	}
	if err != nil {
		return record.MailboxWaitSet{}, err
	}
	return sec.MailboxWaits, nil
}

func engPutSubRecord(ctx context.Context, eng *Engine, id ulid.ULID, rec record.SubRecord) error {
	return eng.PutSubRecord(ctx, id, record.PutSubRecordReq{
		Record:           rec,
		MaxCount:         testMaxSubRecords,
		MaxAggPayload:    testMaxAggPayload,
		OverflowStatus:   testSubStatusRejected,
		RejectOnOverflow: true,
	})
}

func engDelete(ctx context.Context, eng *Engine, id ulid.ULID) error {
	return eng.DeleteRecord(ctx, record.DeleteRecordReq{ID: id})
}

func engDeleteMigration(ctx context.Context, eng *Engine, id ulid.ULID) error {
	return eng.DeleteRecord(ctx, record.DeleteRecordReq{ID: id, SkipOutbox: true})
}

func normalizeMailboxWaitSet(ws record.MailboxWaitSet) record.MailboxWaitSet {
	out := record.MailboxWaitSet{}
	if len(ws.Waits) > 0 {
		out.Waits = append([]record.MailboxWait(nil), ws.Waits...)
		sort.Slice(out.Waits, func(i, j int) bool {
			if out.Waits[i].Mailbox != out.Waits[j].Mailbox {
				return out.Waits[i].Mailbox < out.Waits[j].Mailbox
			}
			return out.Waits[i].WaitID < out.Waits[j].WaitID
		})
	}
	if len(ws.Closed) > 0 {
		out.Closed = append([]string(nil), ws.Closed...)
		sort.Strings(out.Closed)
	}
	if len(ws.Answered) > 0 {
		out.Answered = append([]record.MailboxAnswer(nil), ws.Answered...)
		sort.Slice(out.Answered, func(i, j int) bool {
			if out.Answered[i].Mailbox != out.Answered[j].Mailbox {
				return out.Answered[i].Mailbox < out.Answered[j].Mailbox
			}
			if out.Answered[i].WaitID != out.Answered[j].WaitID {
				return out.Answered[i].WaitID < out.Answered[j].WaitID
			}
			return out.Answered[i].ItemID < out.Answered[j].ItemID
		})
	}
	return out
}
