package engine

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"sort"
	"time"

	"github.com/google/uuid"
	"github.com/inngest/inngest/pkg/statestore"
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

// testLease is a small generic lease handle for internal engine tests.
type testLease struct {
	acquired bool
	token    uint64
	release  func(context.Context) error
}

func (l testLease) Claimed() bool { return l.acquired }

func (l testLease) Release(ctx context.Context) error {
	if l.release == nil {
		return nil
	}
	return l.release(ctx)
}

func testKey128Explicit(acct uuid.UUID, key string) statestore.Key128 {
	return statestore.Key128(digestExplicitKey(auxDomainIdemExplicit, acct, key))
}

func testKey128Implicit(acct, fn uuid.UUID, id ulid.ULID) statestore.Key128 {
	return statestore.Key128(digestImplicitKey(auxDomainIdemImplicit, acct, fn, id))
}

func testClaimKey128(acct, fn uuid.UUID, id ulid.ULID, key string) statestore.Key128 {
	if key != "" {
		return statestore.Key128(digestExplicitKey(auxDomainClaimExplicit, acct, key))
	}
	return statestore.Key128(digestImplicitKey(auxDomainClaimImplicit, acct, fn, id))
}

func testClaimKeyGeneric(acct, fn uuid.UUID, id ulid.ULID, key string) claimKey {
	return claimKey(testClaimKey128(acct, fn, id, key))
}

func testKeysGeneric(id ulid.ULID, acct, fn uuid.UUID, key string) statestore.RecordKeys {
	if key != "" {
		return statestore.RecordKeys{
			LocalKeys: []statestore.Key128{testKey128Explicit(acct, key)},
			GlobalKey: &statestore.GlobalKeyRef{
				Namespace: acct.String(),
				Key:       key,
			},
		}
	}
	return statestore.RecordKeys{
		LocalKeys: []statestore.Key128{testKey128Implicit(acct, fn, id)},
	}
}

func testSimpleKeys(id ulid.ULID, key string) statestore.RecordKeys {
	return testKeysGeneric(id, uuid.Nil, uuid.Nil, key)
}

func testSimpleCreateReq(id ulid.ULID, key string, events ...[]byte) statestore.CreateRecordReq {
	if len(events) == 0 {
		events = [][]byte{[]byte(`{"name":"test/evt"}`)}
	}
	return statestore.CreateRecordReq{
		ID: id,
		Meta: statestore.RecordMeta{
			ID:         id,
			AuxVersion: testAuxVersionUnknown,
		},
		Events: events,
		Keys:   testSimpleKeys(id, key),
	}
}

func testCreateReqFor(id ulid.ULID, acct, fn uuid.UUID, key string, events ...[]byte) statestore.CreateRecordReq {
	if len(events) == 0 {
		events = [][]byte{[]byte(`{"name":"test/evt"}`)}
	}
	return statestore.CreateRecordReq{
		ID: id,
		Meta: statestore.RecordMeta{
			ID:         id,
			AuxVersion: testAuxVersionUnknown,
		},
		Events: events,
		Keys:   testKeysGeneric(id, acct, fn, key),
	}
}

func testMetaPatch(auxVer int64, startedAt time.Time, forcePlan, hasAI bool) statestore.MetaPatch {
	p := statestore.MetaPatch{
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

func (s *idemStore) lookupExplicit(acct uuid.UUID, key string, nowMS int64) (ulid.ULID, bool, bool) {
	if key == "" {
		return ulid.ULID{}, false, false
	}
	return s.lookupKey(explicitIdemKey(acct, key), nowMS)
}

func (s *claimStore) tryClaimGeneric(ck claimKey, nowMS int64) (testLease, error) {
	lease, err := s.tryClaimKey(ck, nowMS)
	if err != nil {
		return testLease{}, err
	}
	if !lease.Acquired {
		return testLease{}, nil
	}
	tok := lease.Token
	return testLease{
		acquired: true,
		token:    tok,
		release: func(_ context.Context) error {
			return s.releaseKey(ck, tok)
		},
	}, nil
}

func (s *claimStore) claimGeneric(ck claimKey, nowMS int64) testLease {
	c, err := s.tryClaimGeneric(ck, nowMS)
	if err != nil {
		return testLease{}
	}
	return c
}

func engAcquireLease(ctx context.Context, eng *Engine, ck statestore.Key128) (testLease, uint64, error) {
	lease, err := eng.AcquireLease(ctx, ck)
	if err != nil {
		return testLease{}, 0, err
	}
	if !lease.Acquired {
		return testLease{}, 0, nil
	}
	tok := lease.Token
	return testLease{
		acquired: true,
		token:    tok,
		release: func(relCtx context.Context) error {
			return eng.ReleaseLease(relCtx, ck, tok)
		},
	}, tok, nil
}

func engClaim(ctx context.Context, eng *Engine, ck statestore.Key128) (testLease, error) {
	c, _, err := engAcquireLease(ctx, eng, ck)
	return c, err
}

func engAppendItem(ctx context.Context, eng *Engine, id ulid.ULID, itemID string, data []byte, metaSizeDelta int64) (bool, error) {
	res, err := eng.AppendItem(ctx, statestore.AppendItemReq{
		ID:            id,
		ItemID:        itemID,
		Data:          data,
		Tag:           testExtractTag(data),
		MetaSizeDelta: metaSizeDelta,
	})
	return res.HasPending, err
}

func engLoadMeta(ctx context.Context, eng *Engine, id ulid.ULID) (statestore.RecordMeta, []string, error) {
	sec, err := eng.LoadSections(ctx, id, statestore.SectionMeta|statestore.SectionOrder)
	if err != nil {
		return statestore.RecordMeta{}, nil, err
	}
	order := sec.Order
	if order == nil {
		order = []string{}
	}
	return sec.Meta, order, nil
}

func engLoadAll(ctx context.Context, eng *Engine, id ulid.ULID) (statestore.RecordSections, error) {
	return eng.LoadSections(ctx, id, statestore.SectionMeta|statestore.SectionEvents|statestore.SectionItems|statestore.SectionOrder)
}

func engLoadItems(ctx context.Context, eng *Engine, id ulid.ULID) (map[string][]byte, error) {
	sec, err := eng.LoadSections(ctx, id, statestore.SectionItems)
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
	sec, err := eng.LoadSections(ctx, id, statestore.SectionEvents)
	if err != nil {
		return nil, err
	}
	return sec.Events, nil
}

func engLoadOrder(ctx context.Context, eng *Engine, id ulid.ULID) ([]string, error) {
	sec, err := eng.LoadSections(ctx, id, statestore.SectionOrder)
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
	sec, err := eng.LoadSections(ctx, id, statestore.SectionPending)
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

func engLoadSubRecords(ctx context.Context, eng *Engine, id ulid.ULID) (map[string]statestore.SubRecord, error) {
	sec, err := eng.LoadSections(ctx, id, statestore.SectionSubRecords)
	if errors.Is(err, statestore.ErrNotFound) {
		return map[string]statestore.SubRecord{}, nil
	}
	if err != nil {
		return nil, err
	}
	out := make(map[string]statestore.SubRecord, len(sec.SubRecords))
	for _, sr := range sec.SubRecords {
		out[sr.Key] = sr
	}
	return out, nil
}

func engLoadMailboxWaits(ctx context.Context, eng *Engine, id ulid.ULID) (statestore.MailboxWaitSet, error) {
	sec, err := eng.LoadSections(ctx, id, statestore.SectionMailboxWaits)
	if errors.Is(err, statestore.ErrNotFound) {
		return statestore.MailboxWaitSet{}, nil
	}
	if err != nil {
		return statestore.MailboxWaitSet{}, err
	}
	return sec.MailboxWaits, nil
}

func engPutSubRecord(ctx context.Context, eng *Engine, id ulid.ULID, rec statestore.SubRecord) error {
	return eng.PutSubRecord(ctx, id, statestore.PutSubRecordReq{
		Record:           rec,
		MaxCount:         testMaxSubRecords,
		MaxAggPayload:    testMaxAggPayload,
		OverflowStatus:   testSubStatusRejected,
		RejectOnOverflow: true,
	})
}

func engDelete(ctx context.Context, eng *Engine, id ulid.ULID) error {
	return eng.DeleteRecord(ctx, statestore.DeleteRecordReq{ID: id})
}

func engDeleteMigration(ctx context.Context, eng *Engine, id ulid.ULID) error {
	return eng.DeleteRecord(ctx, statestore.DeleteRecordReq{ID: id, SkipOutbox: true})
}

func normalizeMailboxWaitSet(ws statestore.MailboxWaitSet) statestore.MailboxWaitSet {
	out := statestore.MailboxWaitSet{}
	if len(ws.Waits) > 0 {
		out.Waits = append([]statestore.MailboxWait(nil), ws.Waits...)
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
		out.Answered = append([]statestore.MailboxAnswer(nil), ws.Answered...)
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
