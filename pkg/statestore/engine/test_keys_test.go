package engine

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/binary"
	"encoding/json"
	"errors"
	"fmt"
	"sort"
	"time"

	"github.com/cespare/xxhash/v2"
	"github.com/google/uuid"
	"github.com/inngest/inngest/pkg/constraintapi"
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

const (
	testFlagForceStepPlan uint8 = 1 << 0
	testFlagHasAI         uint8 = 1 << 1
)

type testRecordMetaBody struct {
	FunctionID            uuid.UUID                    `json:"fn,omitempty"`
	AppID                 uuid.UUID                    `json:"ap,omitempty"`
	EnvID                 uuid.UUID                    `json:"en,omitempty"`
	AccountID             uuid.UUID                    `json:"ac,omitempty"`
	FunctionVersion       int                          `json:"fv,omitempty"`
	SpanID                string                       `json:"sp,omitempty"`
	BatchID               *ulid.ULID                   `json:"bi,omitempty"`
	ScheduledAtMS         *int64                       `json:"sa,omitempty"`
	EventIDs              *[]ulid.ULID                 `json:"ei,omitempty"`
	Idempotency           string                       `json:"id,omitempty"`
	ReplayID              *uuid.UUID                   `json:"ri,omitempty"`
	OriginalRunID         *ulid.ULID                   `json:"or,omitempty"`
	PriorityFactor        *int64                       `json:"pf,omitempty"`
	CustomConcurrencyKeys *[]statev2.CustomConcurrency `json:"cc,omitempty"`
	Context               *map[string]any              `json:"cx,omitempty"`
	Semaphores            *[]constraintapi.Semaphore   `json:"sm,omitempty"`
}

func testEncodeRecordMeta(md statev2.Metadata) (statestore.RecordMeta, error) {
	b := testRecordMetaBody{
		FunctionID:      md.ID.FunctionID,
		AppID:           md.ID.Tenant.AppID,
		EnvID:           md.ID.Tenant.EnvID,
		AccountID:       md.ID.Tenant.AccountID,
		FunctionVersion: md.Config.FunctionVersion,
		SpanID:          md.Config.SpanID,
		BatchID:         md.Config.BatchID,
		Idempotency:     md.Config.Idempotency,
		ReplayID:        md.Config.ReplayID,
		OriginalRunID:   md.Config.OriginalRunID,
		PriorityFactor:  md.Config.PriorityFactor,
	}
	if !md.Config.ScheduledAt.IsZero() {
		ms := md.Config.ScheduledAt.UTC().UnixMilli()
		b.ScheduledAtMS = &ms
	}
	if md.Config.EventIDs != nil {
		cp := append([]ulid.ULID{}, md.Config.EventIDs...)
		b.EventIDs = &cp
	}
	if md.Config.CustomConcurrencyKeys != nil {
		cp := append([]statev2.CustomConcurrency{}, md.Config.CustomConcurrencyKeys...)
		b.CustomConcurrencyKeys = &cp
	}
	if md.Config.Context != nil {
		cp := md.Config.Context
		b.Context = &cp
	}
	if md.Config.Semaphores != nil {
		cp := append([]constraintapi.Semaphore{}, md.Config.Semaphores...)
		b.Semaphores = &cp
	}
	body, err := json.Marshal(b)
	if err != nil {
		return statestore.RecordMeta{}, err
	}
	var uflags uint8
	if md.Config.ForceStepPlan {
		uflags |= testFlagForceStepPlan
	}
	if md.Config.HasAI {
		uflags |= testFlagHasAI
	}
	var startedAtMS int64
	startedAtSet := !md.Config.StartedAt.IsZero()
	if startedAtSet {
		startedAtMS = md.Config.StartedAt.UTC().UnixMilli()
	}
	return statestore.RecordMeta{
		ID:           md.ID.RunID,
		Body:         body,
		MetaSize:     int64(md.Metrics.MetadataSize),
		AuxVersion:   int64(md.Config.RequestVersion),
		UserFlags:    uflags,
		StartedAtSet: startedAtSet,
		StartedAtMS:  startedAtMS,
		EventSize:    md.Metrics.EventSize,
		StateSize:    md.Metrics.StateSize,
		StepCount:    md.Metrics.StepCount,
	}, nil
}

func testDecodeRecordMeta(rm statestore.RecordMeta, order []string, omit bool) (statev2.Metadata, error) {
	var b testRecordMetaBody
	if len(rm.Body) > 0 {
		if err := json.Unmarshal(rm.Body, &b); err != nil {
			return statev2.Metadata{}, err
		}
	}
	cfg := statev2.Config{
		FunctionVersion: b.FunctionVersion,
		SpanID:          b.SpanID,
		BatchID:         b.BatchID,
		RequestVersion:  int(rm.AuxVersion),
		Idempotency:     b.Idempotency,
		HasAI:           rm.UserFlags&testFlagHasAI != 0,
		ReplayID:        b.ReplayID,
		OriginalRunID:   b.OriginalRunID,
		PriorityFactor:  b.PriorityFactor,
		ForceStepPlan:   rm.UserFlags&testFlagForceStepPlan != 0,
	}
	if rm.StartedAtSet {
		cfg.StartedAt = time.UnixMilli(rm.StartedAtMS).UTC()
	}
	if b.ScheduledAtMS != nil {
		cfg.ScheduledAt = time.UnixMilli(*b.ScheduledAtMS).UTC()
	}
	if b.EventIDs != nil {
		cfg.EventIDs = *b.EventIDs
	}
	if b.CustomConcurrencyKeys != nil {
		cfg.CustomConcurrencyKeys = *b.CustomConcurrencyKeys
	}
	if b.Context != nil {
		cfg.Context = *b.Context
	}
	if b.Semaphores != nil {
		cfg.Semaphores = *b.Semaphores
	}
	statev2.InitConfig(&cfg)
	md := statev2.Metadata{
		ID: statev2.ID{
			RunID:      rm.ID,
			FunctionID: b.FunctionID,
			Tenant: statev2.Tenant{
				AppID:     b.AppID,
				EnvID:     b.EnvID,
				AccountID: b.AccountID,
			},
		},
		Config: cfg,
		Metrics: statev2.RunMetrics{
			StateSize:          rm.StateSize,
			EventSize:          rm.EventSize,
			StepCount:          rm.StepCount,
			MetadataSize:       int(rm.MetaSize),
			MetadataSizeLoaded: int(rm.MetaSize),
		},
	}
	if omit {
		md.Stack = nil
		md.Metrics.StepCount = 0
		md.Metrics.StateSize = 0
	} else {
		if order == nil {
			order = []string{}
		}
		md.Stack = order
	}
	return md, nil
}

func testNormalizeEvents(in []json.RawMessage) ([][]byte, int, error) {
	if len(in) == 0 {
		return [][]byte{}, 2, nil
	}
	evSz := 2 + len(in) - 1
	out := make([][]byte, len(in))
	for i, raw := range in {
		if len(raw) == 0 {
			return nil, 0, errors.New("statestore/engine: empty or nil event")
		}
		if !json.Valid(raw) {
			return nil, 0, fmt.Errorf("statestore/engine: invalid event[%d] JSON", i)
		}
		evSz += len(raw)
		out[i] = raw
	}
	return out, evSz, nil
}

func testSectionsToState(sec statestore.RecordSections) (statev2.State, error) {
	md, err := testDecodeRecordMeta(sec.Meta, sec.Order, false)
	if err != nil {
		return statev2.State{}, err
	}
	evts := make([]json.RawMessage, len(sec.Events))
	for i, b := range sec.Events {
		evts[i] = json.RawMessage(b)
	}
	var steps map[string]json.RawMessage
	if sec.Items != nil {
		steps = make(map[string]json.RawMessage, len(sec.Items))
		for k, v := range sec.Items {
			steps[k] = json.RawMessage(v)
		}
	}
	return statev2.State{Metadata: md, Events: evts, Steps: steps}, nil
}

func testCloneMetadata(md statev2.Metadata) statev2.Metadata {
	rm, err := testEncodeRecordMeta(md)
	if err != nil {
		out := md
		statev2.InitConfig(&out.Config)
		return out
	}
	out, err := testDecodeRecordMeta(rm, append([]string{}, md.Stack...), false)
	if err != nil {
		out = md
		statev2.InitConfig(&out.Config)
		return out
	}
	if md.Stack == nil {
		out.Stack = nil
	}
	return out
}

// Test-only statev2 adapters on *Engine for internal white-box tests in package engine.
func (e *Engine) SaveStep(ctx context.Context, id statev2.ID, stepID string, data []byte, metaSizeDelta int64, itemTag string) (bool, error) {
	if itemTag == "" {
		itemTag = testExtractInboxTag(data)
	}
	res, err := e.AppendItem(ctx, statestore.AppendItemReq{
		ID:            id.RunID,
		ItemID:        stepID,
		Data:          data,
		Tag:           itemTag,
		MetaSizeDelta: metaSizeDelta,
	})
	return res.HasPending, err
}

func (e *Engine) SavePending(ctx context.Context, id statev2.ID, pending []string) error {
	return e.SetPending(ctx, id.RunID, pending)
}

func (e *Engine) UpdateMetadata(ctx context.Context, id statev2.ID, cfg statev2.MutableConfig) error {
	rv := int64(cfg.RequestVersion)
	patch := statestore.MetaPatch{
		AuxVersion:    &rv,
		UserFlagsMask: testFlagForceStepPlan,
	}
	if cfg.ForceStepPlan {
		patch.UserFlagsVal |= testFlagForceStepPlan
	}
	if cfg.HasAI {
		patch.UserFlagsMask |= testFlagHasAI
		patch.UserFlagsVal |= testFlagHasAI
	}
	if !cfg.StartedAt.IsZero() {
		ms := cfg.StartedAt.UTC().UnixMilli()
		patch.StartedAtMS = &ms
	}
	return e.UpdateRecordMeta(ctx, id.RunID, patch)
}

func (e *Engine) IncrementMetadataSize(ctx context.Context, id statev2.ID, delta int) error {
	return e.IncrementMetaSize(ctx, id.RunID, int64(delta))
}

func (e *Engine) Delete(ctx context.Context, id statev2.ID, opts ...statev2.DeleteOption) error {
	dopts := statev2.ApplyDeleteOpts(opts)
	return e.DeleteRecord(ctx, statestore.DeleteRecordReq{ID: id.RunID, SkipOutbox: dopts.IsMigration})
}

func (e *Engine) DeleteWithInfo(ctx context.Context, id statev2.ID, opts ...statev2.DeleteOption) ([]DeletedTombstoneInfo, error) {
	dopts := statev2.ApplyDeleteOpts(opts)
	return e.DeleteRecordWithInfo(ctx, statestore.DeleteRecordReq{ID: id.RunID, SkipOutbox: dopts.IsMigration})
}

func (e *Engine) Exists(ctx context.Context, id statev2.ID) (bool, error) {
	return e.RecordExists(ctx, id.RunID)
}

func (e *Engine) LoadMetadata(ctx context.Context, id statev2.ID, opts ...statev2.LoadMetadataOption) (statev2.Metadata, error) {
	lopts := statev2.ApplyLoadMetadataOpts(opts)
	mask := statestore.SectionMeta | statestore.SectionOrder
	if lopts.OmitStackAndStepMetrics {
		mask = statestore.SectionMeta
	}
	sec, err := e.LoadSections(ctx, id.RunID, mask)
	if err != nil {
		return statev2.Metadata{}, err
	}
	return testDecodeRecordMeta(sec.Meta, sec.Order, lopts.OmitStackAndStepMetrics)
}

func (e *Engine) LoadEvents(ctx context.Context, id statev2.ID) ([]json.RawMessage, error) {
	sec, err := e.LoadSections(ctx, id.RunID, statestore.SectionEvents)
	if err != nil {
		return nil, err
	}
	out := make([]json.RawMessage, len(sec.Events))
	for i, b := range sec.Events {
		out[i] = json.RawMessage(b)
	}
	return out, nil
}

func (e *Engine) LoadSteps(ctx context.Context, id statev2.ID) (map[string]json.RawMessage, error) {
	sec, err := e.LoadSections(ctx, id.RunID, statestore.SectionItems)
	if errors.Is(err, statestore.ErrNotFound) {
		return map[string]json.RawMessage{}, nil
	}
	if err != nil {
		return nil, err
	}
	out := make(map[string]json.RawMessage, len(sec.Items))
	for k, v := range sec.Items {
		out[k] = json.RawMessage(v)
	}
	return out, nil
}

func (e *Engine) LoadStepInputs(ctx context.Context, id statev2.ID) (map[string]json.RawMessage, error) {
	sec, err := e.LoadSections(ctx, id.RunID, statestore.SectionItemInputs)
	if errors.Is(err, statestore.ErrNotFound) {
		return map[string]json.RawMessage{}, nil
	}
	if err != nil {
		return nil, err
	}
	out := make(map[string]json.RawMessage, len(sec.ItemInputs))
	for k, v := range sec.ItemInputs {
		out[k] = json.RawMessage(v)
	}
	return out, nil
}

func (e *Engine) LoadStepsWithIDs(ctx context.Context, id statev2.ID, stepIDs []string) (map[string]json.RawMessage, error) {
	items, err := e.LoadItemsByID(ctx, id.RunID, stepIDs)
	if err != nil {
		return nil, err
	}
	out := make(map[string]json.RawMessage, len(items))
	for k, v := range items {
		out[k] = json.RawMessage(v)
	}
	return out, nil
}

func (e *Engine) LoadStack(ctx context.Context, id statev2.ID) ([]string, error) {
	sec, err := e.LoadSections(ctx, id.RunID, statestore.SectionOrder)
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

func (e *Engine) LoadPending(ctx context.Context, id statev2.ID) ([]string, error) {
	sec, err := e.LoadSections(ctx, id.RunID, statestore.SectionPending)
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

func (e *Engine) LoadState(ctx context.Context, id statev2.ID) (statev2.State, error) {
	sec, err := e.LoadSections(ctx, id.RunID, statestore.SectionMeta|statestore.SectionEvents|statestore.SectionItems|statestore.SectionOrder)
	if err != nil {
		return statev2.State{}, err
	}
	return testSectionsToState(sec)
}

func testCreate(ctx context.Context, eng *Engine, cs statev2.CreateState) (statev2.State, error) {
	if len(cs.Events) > 0 && cs.SerializedEvents.Len() > 0 {
		return statev2.State{}, errors.New("statestore/engine: CreateState must not specify both Events and SerializedEvents")
	}
	s := cs
	s.MaterializeEvents()
	evts, evSz, err := testNormalizeEvents(s.Events)
	if err != nil {
		return statev2.State{}, err
	}
	rm, err := testEncodeRecordMeta(s.Metadata)
	if err != nil {
		return statev2.State{}, err
	}
	var items []statestore.KeyedBlob
	for _, st := range s.Steps {
		raw, err := json.Marshal(st.Data)
		if err != nil {
			return statev2.State{}, err
		}
		items = append(items, statestore.KeyedBlob{ID: st.ID, Data: raw, Tag: testExtractInboxTag(raw)})
	}
	var inputs []statestore.KeyedBlob
	for _, st := range s.StepInputs {
		raw, err := json.Marshal(st.Data)
		if err != nil {
			return statev2.State{}, err
		}
		inputs = append(inputs, statestore.KeyedBlob{ID: st.ID, Data: raw})
	}
	sec, err := eng.CreateRecord(ctx, statestore.CreateRecordReq{
		ID:         s.Metadata.ID.RunID,
		Meta:       rm,
		Events:     evts,
		EventSize:  evSz,
		Items:      items,
		ItemInputs: inputs,
		Keys:       testKeysForCreate(s),
	})
	if errors.Is(err, statestore.ErrTombstoned) {
		out := testCloneMetadata(s.Metadata)
		if sec.TombstoneID != (ulid.ULID{}) {
			out.ID.RunID = sec.TombstoneID
		}
		return statev2.State{Metadata: out}, err
	}
	if errors.Is(err, statestore.ErrAlreadyExists) {
		st, decErr := testSectionsToState(sec)
		if decErr != nil {
			return statev2.State{}, decErr
		}
		return st, err
	}
	if err != nil {
		return statev2.State{}, err
	}
	return testSectionsToState(sec)
}

func testMigrate(ctx context.Context, eng *Engine, ms statev2.MigrateState) error {
	evts, evSz, err := testNormalizeEvents(ms.Events)
	if err != nil {
		return err
	}
	rm, err := testEncodeRecordMeta(ms.Metadata)
	if err != nil {
		return err
	}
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
	var items []statestore.KeyedBlob
	seen := make(map[string]struct{}, len(ms.Steps))
	for _, sid := range ms.Stack {
		if raw, ok := ms.Steps[sid]; ok {
			if _, dup := seen[sid]; dup {
				continue
			}
			seen[sid] = struct{}{}
			items = append(items, statestore.KeyedBlob{ID: sid, Data: raw, Tag: testExtractInboxTag(raw)})
		}
	}
	var extra []string
	for sid := range ms.Steps {
		if _, ok := seen[sid]; !ok {
			extra = append(extra, sid)
		}
	}
	sort.Strings(extra)
	for _, sid := range extra {
		raw := ms.Steps[sid]
		items = append(items, statestore.KeyedBlob{ID: sid, Data: raw, Tag: testExtractInboxTag(raw)})
	}
	var inputs []statestore.KeyedBlob
	var inKeys []string
	for k := range ms.StepInputs {
		inKeys = append(inKeys, k)
	}
	sort.Strings(inKeys)
	for _, k := range inKeys {
		inputs = append(inputs, statestore.KeyedBlob{ID: k, Data: ms.StepInputs[k]})
	}
	_, err = eng.CreateRecord(ctx, statestore.CreateRecordReq{
		ID:              ms.Metadata.ID.RunID,
		Meta:            rm,
		Events:          evts,
		EventSize:       evSz,
		Items:           items,
		ItemInputs:      inputs,
		Order:           ms.Stack,
		Pending:         ms.PendingSteps,
		SubRecords:      subs,
		MailboxWaits:    mbWaits,
		Keys:            testKeysForMigrate(ms),
		ReplaceIfExists: true,
	})
	return err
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
	return eng.PutSubRecord(ctx, id.RunID, statestore.PutSubRecordReq{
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
	return eng.SetSubRecordStatus(ctx, id.RunID, hashedID, uint8(status), status == enums.DeferStatusAborted)
}

func testSaveRejectedDefer(ctx context.Context, eng *Engine, id statev2.ID, fnSlug, hashedID string) error {
	return eng.PutSubRecord(ctx, id.RunID, statestore.PutSubRecordReq{
		Record: statestore.SubRecord{
			Key:    hashedID,
			Label:  fnSlug,
			Status: uint8(enums.DeferStatusRejected),
		},
		MaxCount: consts.MaxDefersPerRun,
	})
}

func testLoadDefers(ctx context.Context, eng *Engine, id statev2.ID) (map[string]statev2.Defer, error) {
	sec, err := eng.LoadSections(ctx, id.RunID, statestore.SectionSubRecords)
	if errors.Is(err, statestore.ErrNotFound) {
		return map[string]statev2.Defer{}, nil
	}
	if err != nil {
		return nil, err
	}
	out := make(map[string]statev2.Defer, len(sec.SubRecords))
	for _, sr := range sec.SubRecords {
		var in, meta json.RawMessage
		if len(sr.Payload) > 0 {
			in = json.RawMessage(sr.Payload)
		}
		if len(sr.Meta) > 0 {
			meta = json.RawMessage(sr.Meta)
		}
		out[sr.Key] = statev2.Defer{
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
	sec, err := eng.LoadSections(ctx, id.RunID, statestore.SectionSubRecordsMeta)
	if errors.Is(err, statestore.ErrNotFound) {
		return map[string]statev2.DeferMeta{}, nil
	}
	if err != nil {
		return nil, err
	}
	out := make(map[string]statev2.DeferMeta, len(sec.SubRecordsMeta))
	for _, sm := range sec.SubRecordsMeta {
		var meta json.RawMessage
		if sm.HasMeta && len(sm.Meta) > 0 {
			meta = json.RawMessage(sm.Meta)
		}
		out[sm.Key] = statev2.DeferMeta{
			FnSlug:         sm.Label,
			HashedID:       sm.Key,
			ScheduleStatus: enums.DeferStatus(sm.Status),
			Meta:           meta,
		}
	}
	return out, nil
}

func testSaveInboxMessage(ctx context.Context, eng *Engine, id statev2.ID, msg statev2.InboxMessage) (*statev2.InboxWake, error) {
	w, err := eng.SaveMailboxItem(ctx, id.RunID, statestore.MailboxAppendReq{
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
	w, err := eng.RecordMailboxWait(ctx, id.RunID, testInboxWaitToMailbox(wait))
	return testMailboxWakeToInbox(w), err
}

func testTimeoutInboxWait(ctx context.Context, eng *Engine, id statev2.ID, inbox, waitID string, data []byte) (*statev2.InboxWake, error) {
	w, err := eng.TimeoutMailboxWait(ctx, id.RunID, inbox, waitID, data)
	return testMailboxWakeToInbox(w), err
}

func testCloseInbox(ctx context.Context, eng *Engine, id statev2.ID, closing statev2.InboxClose) (*statev2.InboxWake, bool, error) {
	w, hp, err := eng.CloseMailbox(ctx, id.RunID, statestore.MailboxClose{Mailbox: closing.Inbox, ItemID: closing.StepID})
	return testMailboxWakeToInbox(w), hp, err
}

func testLoadInboxWaits(ctx context.Context, eng *Engine, id statev2.ID) (statev2.InboxWaitSet, error) {
	sec, err := eng.LoadSections(ctx, id.RunID, statestore.SectionMailboxWaits)
	if errors.Is(err, statestore.ErrNotFound) {
		return statev2.InboxWaitSet{}, nil
	}
	if err != nil {
		return statev2.InboxWaitSet{}, err
	}
	ws := sec.MailboxWaits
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
