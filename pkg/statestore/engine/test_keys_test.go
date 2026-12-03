package engine

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/binary"
	"encoding/json"
	"errors"
	"fmt"

	"github.com/cespare/xxhash/v2"
	"github.com/google/uuid"
	"github.com/inngest/inngest/pkg/consts"
	"github.com/inngest/inngest/pkg/enums"
	"github.com/inngest/inngest/pkg/execution/state"
	statev2 "github.com/inngest/inngest/pkg/execution/state/v2"
	"github.com/inngest/inngest/pkg/statestore"
	"github.com/oklog/ulid/v2"
)

const (
	auxDomainIdemExplicit  byte = 0x01
	auxDomainIdemImplicit  byte = 0x02
	auxDomainClaimExplicit byte = 0x03
	auxDomainClaimImplicit byte = 0x04

	auxDigestTagMask      byte = 0xFC
	testDigestTagExplicit byte = 0x00
	testDigestTagImplicit byte = 0x01
	testDigestStackBuf    = 1 + 16 + 256
)

func digestExplicitKey(domain byte, accountID uuid.UUID, key string) [16]byte {
	needed := 1 + 16 + len(key)
	var sum [32]byte
	if needed <= testDigestStackBuf {
		var buf [testDigestStackBuf]byte
		buf[0] = domain
		copy(buf[1:17], accountID[:])
		copy(buf[17:needed], key)
		sum = sha256.Sum256(buf[:needed])
	} else {
		buf := make([]byte, needed)
		buf[0] = domain
		copy(buf[1:17], accountID[:])
		copy(buf[17:], key)
		sum = sha256.Sum256(buf)
	}
	var out [16]byte
	copy(out[:], sum[:16])
	out[0] = (out[0] & auxDigestTagMask) | testDigestTagExplicit
	return out
}

func digestImplicitKey(domain byte, accountID, fnID uuid.UUID, runID ulid.ULID) [16]byte {
	var buf [1 + 16 + 16 + 16]byte
	buf[0] = domain
	copy(buf[1:17], accountID[:])
	copy(buf[17:33], fnID[:])
	copy(buf[33:49], runID[:])
	h1 := xxhash.Sum64(buf[:])
	buf[0] = domain ^ 0x80
	h2 := xxhash.Sum64(buf[:])
	var out [16]byte
	binary.LittleEndian.PutUint64(out[0:8], h1)
	binary.LittleEndian.PutUint64(out[8:16], h2)
	out[0] = (out[0] & auxDigestTagMask) | testDigestTagImplicit
	return out
}

func testExplicitIdemKey(accountID uuid.UUID, key string) idemKey {
	return idemKey(digestExplicitKey(auxDomainIdemExplicit, accountID, key))
}

func testImplicitIdemKey(accountID, fnID uuid.UUID, runID ulid.ULID) idemKey {
	return idemKey(digestImplicitKey(auxDomainIdemImplicit, accountID, fnID, runID))
}

func testIdemKeyForRun(accountID, fnID uuid.UUID, runID ulid.ULID, key string) idemKey {
	if key != "" {
		return testExplicitIdemKey(accountID, key)
	}
	return testImplicitIdemKey(accountID, fnID, runID)
}

func testClaimKeyForMetadata(md statev2.Metadata) claimKey {
	if md.Config.Idempotency != "" {
		return claimKey(digestExplicitKey(auxDomainClaimExplicit, md.ID.Tenant.AccountID, md.Config.Idempotency))
	}
	return claimKey(digestImplicitKey(auxDomainClaimImplicit, md.ID.Tenant.AccountID, md.ID.FunctionID, md.ID.RunID))
}

func explicitIdemKey(accountID uuid.UUID, key string) idemKey {
	return testExplicitIdemKey(accountID, key)
}

func implicitIdemKey(accountID, fnID uuid.UUID, runID ulid.ULID) idemKey {
	return testImplicitIdemKey(accountID, fnID, runID)
}

func explicitClaimKey(accountID uuid.UUID, key string) claimKey {
	return claimKey(digestExplicitKey(auxDomainClaimExplicit, accountID, key))
}

func implicitClaimKey(accountID, fnID uuid.UUID, runID ulid.ULID) claimKey {
	return claimKey(digestImplicitKey(auxDomainClaimImplicit, accountID, fnID, runID))
}

func claimKeyForMetadata(md statev2.Metadata) claimKey {
	return testClaimKeyForMetadata(md)
}

func (s *idemStore) lockStripe(accountID uuid.UUID, key string) (*idemStripe, idemKey) {
	ik := explicitIdemKey(accountID, key)
	return s.lockStripeKey(ik), ik
}

func (s *idemStore) lockEmptyStripe(accountID, fnID uuid.UUID, runID ulid.ULID) (*idemStripe, idemKey) {
	ik := implicitIdemKey(accountID, fnID, runID)
	return s.lockStripeKey(ik), ik
}

func (s *idemStore) lockStripeForRun(accountID, fnID uuid.UUID, runID ulid.ULID, key string) (*idemStripe, idemKey) {
	ik := testIdemKeyForRun(accountID, fnID, runID, key)
	return s.lockStripeKey(ik), ik
}

func (s *idemStore) tombstoneLocked(st *idemStripe, accountID uuid.UUID, key string, runID ulid.ULID, nowMS int64) bool {
	if key == "" {
		return false
	}
	return s.tombstoneKeyLocked(st, explicitIdemKey(accountID, key), runID, nowMS)
}

func (s *idemStore) tombstoneEmptyLocked(st *idemStripe, accountID, fnID uuid.UUID, runID ulid.ULID, nowMS int64) bool {
	return s.tombstoneKeyLocked(st, implicitIdemKey(accountID, fnID, runID), runID, nowMS)
}

func (s *idemStore) lookup(accountID uuid.UUID, key string, nowMS int64) *statev2.IdempotencyEntry {
	if key == "" {
		return nil
	}
	runID, isTomb, found := s.lookupKey(explicitIdemKey(accountID, key), nowMS)
	if !found {
		return nil
	}
	return &statev2.IdempotencyEntry{RunID: runID, IsTombstone: isTomb}
}

func (s *idemStore) seedClaim(accountID uuid.UUID, key string, runID ulid.ULID, nowMS int64) {
	if key == "" {
		return
	}
	s.seedClaimKey(explicitIdemKey(accountID, key), runID, nowMS)
}

func (s *claimStore) tryClaim(md statev2.Metadata, nowMS int64) (statev2.FinalizationClaim, error) {
	ck := claimKeyForMetadata(md)
	lease, err := s.tryClaimKey(ck, nowMS)
	if err != nil {
		return statev2.FinalizationClaim{}, err
	}
	if !lease.Acquired {
		return statev2.NewFinalizationClaim(false, nil), nil
	}
	tok := lease.Token
	return statev2.NewFinalizationClaim(true, func(_ context.Context) error {
		return s.releaseKey(ck, tok)
	}), nil
}

func (s *claimStore) claim(md statev2.Metadata, nowMS int64) statev2.FinalizationClaim {
	c, err := s.tryClaim(md, nowMS)
	if err != nil {
		return statev2.NewFinalizationClaim(false, nil)
	}
	return c
}

func testRecordKeys(id statev2.ID, key string) statestore.RecordKeys {
	if key != "" {
		return statestore.RecordKeys{
			LocalKeys: []statestore.Key128{statestore.Key128(testExplicitIdemKey(id.Tenant.AccountID, key))},
			GlobalKey: &statestore.GlobalKeyRef{
				Namespace: id.Tenant.AccountID.String(),
				Key:       key,
			},
		}
	}
	return statestore.RecordKeys{
		LocalKeys: []statestore.Key128{statestore.Key128(testImplicitIdemKey(id.Tenant.AccountID, id.FunctionID, id.RunID))},
	}
}

func testKeysForCreate(cs statev2.CreateState) statestore.RecordKeys {
	return testRecordKeys(cs.Metadata.ID, cs.Metadata.Config.Idempotency)
}

func testKeysForMigrate(ms statev2.MigrateState) statestore.RecordKeys {
	return testRecordKeys(ms.Metadata.ID, ms.Metadata.Config.Idempotency)
}

func testExtractInboxTag(raw []byte) string {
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

func testCreate(ctx context.Context, eng *Engine, cs statev2.CreateState) (statev2.State, error) {
	var tags map[string]string
	for _, st := range cs.Steps {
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
		if tag := testExtractInboxTag(raw); tag != "" {
			if tags == nil {
				tags = make(map[string]string)
			}
			tags[st.ID] = tag
		}
	}
	return eng.Create(ctx, cs, testKeysForCreate(cs), tags)
}

func testMigrate(ctx context.Context, eng *Engine, ms statev2.MigrateState) error {
	var subs []statestore.SubRecord
	for k, d := range ms.Defers {
		key := d.HashedID
		if key == "" {
			key = k
		}
		subs = append(subs, statestore.SubRecord{
			Key:     key,
			Label:   d.FnSlug,
			Status:  uint8(d.ScheduleStatus),
			Meta:    d.Meta,
			Payload: d.Input,
		})
	}
	var mbWaits statestore.MailboxWaitSet
	for _, w := range ms.InboxWaits.Waits {
		mbWaits.Waits = append(mbWaits.Waits, testInboxWaitToMailbox(w))
	}
	mbWaits.Closed = append([]string(nil), ms.InboxWaits.Closed...)
	for _, a := range ms.InboxWaits.Answered {
		mbWaits.Answered = append(mbWaits.Answered, statestore.MailboxAnswer{
			Mailbox: a.Inbox,
			WaitID:  a.WaitID,
			ItemID:  a.MessageStep,
		})
	}
	var tags map[string]string
	for sid, raw := range ms.Steps {
		if tag := testExtractInboxTag(raw); tag != "" {
			if tags == nil {
				tags = make(map[string]string)
			}
			tags[sid] = tag
		}
	}
	clean := ms
	clean.Defers = nil
	clean.InboxWaits = statev2.InboxWaitSet{}
	return eng.Migrate(ctx, clean, testKeysForMigrate(ms), subs, mbWaits, tags)
}

type testInboxWaitMeta struct {
	Timer               bool   `json:"t,omitempty"`
	Incoming            string `json:"inc,omitempty"`
	GroupID             string `json:"gid,omitempty"`
	MaxAttempts         *int   `json:"ma,omitempty"`
	ParallelMode        int    `json:"pm,omitempty"`
	ParallelCoalesceKey string `json:"pck,omitempty"`
}

func testInboxWaitToMailbox(w statev2.InboxWait) statestore.MailboxWait {
	var meta []byte
	if w.Timer || w.Incoming != "" || w.GroupID != "" || w.MaxAttempts != nil || w.ParallelMode != 0 || w.ParallelCoalesceKey != "" {
		meta, _ = json.Marshal(testInboxWaitMeta{
			Timer:               w.Timer,
			Incoming:            w.Incoming,
			GroupID:             w.GroupID,
			MaxAttempts:         w.MaxAttempts,
			ParallelMode:        int(w.ParallelMode),
			ParallelCoalesceKey: w.ParallelCoalesceKey,
		})
	}
	var batch *statestore.MailboxBatch
	if w.Batch != nil {
		b := &statestore.MailboxBatch{Drain: w.Batch.Drain, Unread: w.Batch.Unread}
		if w.Batch.Max != nil {
			v := *w.Batch.Max
			b.Max = &v
		}
		batch = b
	}
	return statestore.MailboxWait{
		Mailbox:        w.Inbox,
		WaitID:         w.ID,
		SeenItemID:     w.Seen,
		RequirePending: w.ParallelCoalesceKey != "",
		Batch:          batch,
		Meta:           meta,
	}
}

func testMailboxWaitToInbox(mw statestore.MailboxWait) statev2.InboxWait {
	w := statev2.InboxWait{ID: mw.WaitID, Inbox: mw.Mailbox, Seen: mw.SeenItemID}
	if mw.Batch != nil {
		b := &statev2.InboxBatch{Drain: mw.Batch.Drain, Unread: mw.Batch.Unread}
		if mw.Batch.Max != nil {
			v := *mw.Batch.Max
			b.Max = &v
		}
		w.Batch = b
	}
	if len(mw.Meta) > 0 {
		var m testInboxWaitMeta
		_ = json.Unmarshal(mw.Meta, &m)
		w.Timer = m.Timer
		w.Incoming = m.Incoming
		w.GroupID = m.GroupID
		w.MaxAttempts = m.MaxAttempts
		w.ParallelMode = enums.ParallelMode(m.ParallelMode)
		w.ParallelCoalesceKey = m.ParallelCoalesceKey
	}
	return w
}

func testMailboxWakeToInbox(w *statestore.MailboxWake) *statev2.InboxWake {
	if w == nil {
		return nil
	}
	return &statev2.InboxWake{
		Wait:        testMailboxWaitToInbox(w.Wait),
		MessageStep: w.ItemID,
		TimedOut:    w.TimedOut,
		Closed:      w.Closed,
		HasPending:  w.HasPending,
		Ended:       w.Ended,
	}
}

func testSaveDefer(ctx context.Context, eng *Engine, id statev2.ID, d statev2.Defer) error {
	return eng.PutSubRecord(ctx, id, statestore.PutSubRecordReq{
		Record: statestore.SubRecord{
			Key:     d.HashedID,
			Label:   d.FnSlug,
			Status:  uint8(d.ScheduleStatus),
			Meta:    d.Meta,
			Payload: d.Input,
		},
		MaxCount:         consts.MaxDefersPerRun,
		MaxAggPayload:    consts.MaxDeferInputAggregateSize,
		OverflowStatus:   uint8(enums.DeferStatusRejected),
		RejectOnOverflow: true,
	})
}

func testSetDeferStatus(ctx context.Context, eng *Engine, id statev2.ID, hashedID string, status enums.DeferStatus) error {
	return eng.SetSubRecordStatus(ctx, id, hashedID, uint8(status), status == enums.DeferStatusAborted)
}

func testSaveRejectedDefer(ctx context.Context, eng *Engine, id statev2.ID, fnSlug, hashedID string) error {
	return eng.PutSubRecord(ctx, id, statestore.PutSubRecordReq{
		Record: statestore.SubRecord{
			Key:    hashedID,
			Label:  fnSlug,
			Status: uint8(enums.DeferStatusRejected),
		},
		MaxCount: consts.MaxDefersPerRun,
	})
}

func testLoadDefers(ctx context.Context, eng *Engine, id statev2.ID) (map[string]statev2.Defer, error) {
	subs, err := eng.LoadSubRecords(ctx, id)
	if err != nil {
		return nil, err
	}
	out := make(map[string]statev2.Defer, len(subs))
	for k, sr := range subs {
		var in, meta json.RawMessage
		if len(sr.Payload) > 0 {
			in = json.RawMessage(sr.Payload)
		}
		if len(sr.Meta) > 0 {
			meta = json.RawMessage(sr.Meta)
		}
		out[k] = statev2.Defer{
			FnSlug:         sr.Label,
			HashedID:       sr.Key,
			ScheduleStatus: enums.DeferStatus(sr.Status),
			Input:          in,
			Meta:           meta,
		}
	}
	return out, nil
}

func testLoadDefersMeta(ctx context.Context, eng *Engine, id statev2.ID) (map[string]statev2.DeferMeta, error) {
	metas, err := eng.LoadSubRecordsMeta(ctx, id)
	if err != nil {
		return nil, err
	}
	out := make(map[string]statev2.DeferMeta, len(metas))
	for k, sm := range metas {
		var meta json.RawMessage
		if sm.HasMeta && len(sm.Meta) > 0 {
			meta = json.RawMessage(sm.Meta)
		}
		out[k] = statev2.DeferMeta{
			FnSlug:         sm.Label,
			HashedID:       sm.Key,
			ScheduleStatus: enums.DeferStatus(sm.Status),
			Meta:           meta,
		}
	}
	return out, nil
}

func testSaveInboxMessage(ctx context.Context, eng *Engine, id statev2.ID, msg statev2.InboxMessage) (*statev2.InboxWake, error) {
	w, err := eng.SaveMailboxItem(ctx, id, statestore.MailboxAppendReq{
		Mailbox:      msg.Inbox,
		ItemID:       msg.StepID,
		Value:        msg.Value,
		ItemTag:      testExtractInboxTag(msg.Value),
		MaxItems:     msg.MaxSteps,
		MaxStateSize: msg.MaxStateSize,
	})
	return testMailboxWakeToInbox(w), err
}

func testRecordInboxWait(ctx context.Context, eng *Engine, id statev2.ID, wait statev2.InboxWait) (*statev2.InboxWake, error) {
	w, err := eng.RecordMailboxWait(ctx, id, testInboxWaitToMailbox(wait))
	return testMailboxWakeToInbox(w), err
}

func testTimeoutInboxWait(ctx context.Context, eng *Engine, id statev2.ID, inbox, waitID string, data []byte) (*statev2.InboxWake, error) {
	w, err := eng.TimeoutMailboxWait(ctx, id, inbox, waitID, data)
	return testMailboxWakeToInbox(w), err
}

func testCloseInbox(ctx context.Context, eng *Engine, id statev2.ID, closing statev2.InboxClose) (*statev2.InboxWake, bool, error) {
	w, hp, err := eng.CloseMailbox(ctx, id, statestore.MailboxClose{Mailbox: closing.Inbox, ItemID: closing.StepID})
	return testMailboxWakeToInbox(w), hp, err
}

func testLoadInboxWaits(ctx context.Context, eng *Engine, id statev2.ID) (statev2.InboxWaitSet, error) {
	ws, err := eng.LoadMailboxWaits(ctx, id)
	if err != nil {
		return statev2.InboxWaitSet{}, err
	}
	var out statev2.InboxWaitSet
	if len(ws.Waits) > 0 {
		out.Waits = make([]statev2.InboxWait, len(ws.Waits))
		for i, mw := range ws.Waits {
			out.Waits[i] = testMailboxWaitToInbox(mw)
		}
	}
	if len(ws.Closed) > 0 {
		out.Closed = append([]string(nil), ws.Closed...)
	}
	if len(ws.Answered) > 0 {
		out.Answered = make([]statev2.InboxAnswer, len(ws.Answered))
		for i, a := range ws.Answered {
			out.Answered[i] = statev2.InboxAnswer{Inbox: a.Mailbox, WaitID: a.WaitID, MessageStep: a.ItemID}
		}
	}
	return out, nil
}

func testLookupIdem(ctx context.Context, eng *Engine, id statev2.ID, key string) (*statev2.IdempotencyEntry, error) {
	if key == "" {
		return nil, nil
	}
	res, err := eng.LookupLocalKey(ctx, statestore.Key128(testExplicitIdemKey(id.Tenant.AccountID, key)))
	if err != nil {
		return nil, err
	}
	switch res.Status {
	case statestore.TTLKeyExists:
		return &statev2.IdempotencyEntry{RunID: res.Value, IsTombstone: false}, nil
	case statestore.TTLKeyTombstone:
		return &statev2.IdempotencyEntry{RunID: res.Value, IsTombstone: true}, nil
	default:
		return nil, nil
	}
}

func testAcquireClaim(ctx context.Context, eng *Engine, md statev2.Metadata) (statev2.FinalizationClaim, uint64, error) {
	ck := statestore.Key128(testClaimKeyForMetadata(md))
	lease, err := eng.AcquireLease(ctx, ck)
	if err != nil {
		return statev2.FinalizationClaim{}, 0, err
	}
	if !lease.Acquired {
		return statev2.NewFinalizationClaim(false, nil), 0, nil
	}
	tok := lease.Token
	return statev2.NewFinalizationClaim(true, func(relCtx context.Context) error {
		return eng.ReleaseLease(relCtx, ck, tok)
	}), tok, nil
}

func testClaim(ctx context.Context, eng *Engine, md statev2.Metadata) (statev2.FinalizationClaim, error) {
	c, _, err := testAcquireClaim(ctx, eng, md)
	return c, err
}

func testReleaseClaim(ctx context.Context, eng *Engine, md statev2.Metadata, token uint64) error {
	return eng.ReleaseLease(ctx, statestore.Key128(testClaimKeyForMetadata(md)), token)
}

func testConsumePause(ctx context.Context, eng *Engine, p state.Pause, opts state.ConsumePauseOpts) (state.ConsumePauseResult, error) {
	if p.DataKey == "" {
		return state.ConsumePauseResult{DidConsume: true}, nil
	}
	id := statev2.IDFromPause(p)
	var raw []byte
	if b, ok := opts.Data.([]byte); ok && json.Valid(b) {
		raw = b
	} else {
		var err error
		raw, err = json.Marshal(opts.Data)
		if err != nil {
			return state.ConsumePauseResult{}, fmt.Errorf("engine test: marshal pause data: %w", err)
		}
	}
	hasPending, err := eng.SaveStep(ctx, id, p.DataKey, raw, 0, testExtractInboxTag(raw))
	switch {
	case err == nil:
		return state.ConsumePauseResult{DidConsume: true, HasPendingSteps: hasPending}, nil
	case errors.Is(err, statestore.ErrIdempotentItem):
		return state.ConsumePauseResult{DidConsume: true, HasPendingSteps: hasPending}, nil
	case errors.Is(err, statestore.ErrDuplicateItem):
		return state.ConsumePauseResult{DidConsume: false, HasPendingSteps: false}, nil
	default:
		return state.ConsumePauseResult{}, err
	}
}
