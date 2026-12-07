package statestore

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"sort"
	"time"

	"github.com/google/uuid"
	"github.com/inngest/inngest/pkg/constraintapi"
	"github.com/inngest/inngest/pkg/enums"
	statev2 "github.com/inngest/inngest/pkg/execution/state/v2"
	rootstatestore "github.com/inngest/inngest/pkg/experimental/statestore"
	"github.com/oklog/ulid/v2"
)

// --- RecordMeta <-> statev2.Metadata mapping ---
//
// Hot scalar fields (AuxVersion <-> RequestVersion, UserFlags <-> ForceStepPlan/HasAI,
// StartedAtMS <-> StartedAt, MetaSize <-> MetadataSize, EventSize, StateSize, StepCount)
// live in pkg/statestore's typed RecordMeta header so hot reads and updates never
// decode Body. The remaining immutable identity and Config fields are JSON-encoded
// inside RecordMeta.Body (RunID lives exclusively in RecordMeta.ID so phantom-claim
// recovery can substitute ID without re-encoding Body).

const (
	userFlagForceStepPlan uint8 = 1 << 0
	userFlagHasAI         uint8 = 1 << 1
)

type recordMetaBody struct {
	FunctionID            uuid.UUID                       `json:"fn,omitempty"`
	AppID                 uuid.UUID                       `json:"ap,omitempty"`
	EnvID                 uuid.UUID                       `json:"en,omitempty"`
	AccountID             uuid.UUID                       `json:"ac,omitempty"`
	FunctionVersion       int                             `json:"fv,omitempty"`
	SpanID                string                          `json:"sp,omitempty"`
	BatchID               *ulid.ULID                      `json:"bi,omitempty"`
	ScheduledAtMS         *int64                          `json:"sa,omitempty"`
	EventIDs              *[]ulid.ULID                    `json:"ei,omitempty"`
	Idempotency           string                          `json:"id,omitempty"`
	ReplayID              *uuid.UUID                      `json:"ri,omitempty"`
	OriginalRunID         *ulid.ULID                      `json:"or,omitempty"`
	PriorityFactor        *int64                          `json:"pf,omitempty"`
	CustomConcurrencyKeys *[]statev2.CustomConcurrency    `json:"cc,omitempty"`
	Context               *map[string]any                 `json:"cx,omitempty"`
	Semaphores            *[]constraintapi.Semaphore      `json:"sm,omitempty"`
}

// ExecutionState holds the composite subset of run state requested by
// LoadExecutionState alongside the shard WAL LSN observed at read time.
type ExecutionState struct {
	RunLSN         uint64
	Metadata       statev2.Metadata
	Events         []json.RawMessage
	Steps          map[string]json.RawMessage
	StepInputs     map[string]json.RawMessage
	Stack          []string
	Pending        []string
	SubRecordsMeta map[string]rootstatestore.SubRecordMeta
	MailboxWaits   rootstatestore.MailboxWaitSet
}

func encodeRecordMeta(md statev2.Metadata) (rootstatestore.RecordMeta, error) {
	b := recordMetaBody{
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
		return rootstatestore.RecordMeta{}, fmt.Errorf("statestore: marshal record metadata body: %w", err)
	}

	var uflags uint8
	if md.Config.ForceStepPlan {
		uflags |= userFlagForceStepPlan
	}
	if md.Config.HasAI {
		uflags |= userFlagHasAI
	}
	var startedAtMS int64
	startedAtSet := !md.Config.StartedAt.IsZero()
	if startedAtSet {
		startedAtMS = md.Config.StartedAt.UTC().UnixMilli()
	}

	return rootstatestore.RecordMeta{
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

func decodeRecordMeta(rm rootstatestore.RecordMeta, order []string, omitStackAndMetrics bool) (statev2.Metadata, error) {
	var b recordMetaBody
	if len(rm.Body) > 0 {
		if err := json.Unmarshal(rm.Body, &b); err != nil {
			return statev2.Metadata{}, fmt.Errorf("statestore: unmarshal record metadata body: %w", err)
		}
	}

	cfg := statev2.Config{
		FunctionVersion: b.FunctionVersion,
		SpanID:          b.SpanID,
		BatchID:         b.BatchID,
		RequestVersion:  int(rm.AuxVersion),
		Idempotency:     b.Idempotency,
		HasAI:           rm.UserFlags&userFlagHasAI != 0,
		ReplayID:        b.ReplayID,
		OriginalRunID:   b.OriginalRunID,
		PriorityFactor:  b.PriorityFactor,
		ForceStepPlan:   rm.UserFlags&userFlagForceStepPlan != 0,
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
	if omitStackAndMetrics {
		md.Stack = nil
		md.Metrics.StepCount = 0
		md.Metrics.StateSize = 0
	} else if order != nil {
		md.Stack = order
	}
	return md, nil
}

func mutableConfigToMetaPatch(cfg statev2.MutableConfig) rootstatestore.MetaPatch {
	reqVer := int64(cfg.RequestVersion)
	patch := rootstatestore.MetaPatch{
		AuxVersion:    &reqVer,
		UserFlagsMask: userFlagForceStepPlan,
	}
	if cfg.ForceStepPlan {
		patch.UserFlagsVal |= userFlagForceStepPlan
	}
	if cfg.HasAI {
		// HasAI is sticky once set on a run.
		patch.UserFlagsMask |= userFlagHasAI
		patch.UserFlagsVal |= userFlagHasAI
	}
	if !cfg.StartedAt.IsZero() {
		ms := cfg.StartedAt.UTC().UnixMilli()
		patch.StartedAtMS = &ms
	}
	return patch
}

func normalizeEvents(in []json.RawMessage) ([][]byte, int, error) {
	if len(in) == 0 {
		return [][]byte{}, 2, nil // "[]"
	}
	eventSize := 2 + len(in) - 1 // '[' + ']' + commas
	out := make([][]byte, len(in))
	for i, raw := range in {
		if len(raw) == 0 {
			return nil, 0, errors.New("statestore: empty or nil event")
		}
		if !json.Valid(raw) {
			return nil, 0, fmt.Errorf("statestore: invalid event[%d] JSON", i)
		}
		eventSize += len(raw)
		out[i] = raw
	}
	return out, eventSize, nil
}

func bytesToRawMessages(in [][]byte) []json.RawMessage {
	if in == nil {
		return nil
	}
	out := make([]json.RawMessage, len(in))
	for i, b := range in {
		if b != nil {
			out[i] = json.RawMessage(b)
		}
	}
	return out
}

func byteMapToRawMessageMap(in map[string][]byte) map[string]json.RawMessage {
	if in == nil {
		return map[string]json.RawMessage{}
	}
	out := make(map[string]json.RawMessage, len(in))
	for k, v := range in {
		if v != nil {
			out[k] = json.RawMessage(v)
		} else {
			out[k] = nil
		}
	}
	return out
}

func createStateToRecordReq(st statev2.CreateState) (rootstatestore.CreateRecordReq, error) {
	if len(st.Events) > 0 && st.SerializedEvents.Len() > 0 {
		return rootstatestore.CreateRecordReq{}, errors.New("statestore: CreateState must not specify both Events and SerializedEvents")
	}
	cs := st
	cs.MaterializeEvents()

	evts, eventSize, err := normalizeEvents(cs.Events)
	if err != nil {
		return rootstatestore.CreateRecordReq{}, err
	}
	rm, err := encodeRecordMeta(cs.Metadata)
	if err != nil {
		return rootstatestore.CreateRecordReq{}, err
	}

	var items []rootstatestore.KeyedBlob
	if len(cs.Steps) > 0 {
		items = make([]rootstatestore.KeyedBlob, len(cs.Steps))
		for i, step := range cs.Steps {
			raw, err := json.Marshal(step.Data)
			if err != nil {
				return rootstatestore.CreateRecordReq{}, fmt.Errorf("statestore: marshal create step %q: %w", step.ID, err)
			}
			items[i] = rootstatestore.KeyedBlob{
				ID:   step.ID,
				Data: raw,
				Tag:  extractInboxTag(raw),
			}
		}
	}

	var itemInputs []rootstatestore.KeyedBlob
	if len(cs.StepInputs) > 0 {
		itemInputs = make([]rootstatestore.KeyedBlob, len(cs.StepInputs))
		for i, inp := range cs.StepInputs {
			raw, err := json.Marshal(inp.Data)
			if err != nil {
				return rootstatestore.CreateRecordReq{}, fmt.Errorf("statestore: marshal create step input %q: %w", inp.ID, err)
			}
			itemInputs[i] = rootstatestore.KeyedBlob{
				ID:   inp.ID,
				Data: raw,
			}
		}
	}

	return rootstatestore.CreateRecordReq{
		ID:         cs.Metadata.ID.RunID,
		Meta:       rm,
		Events:     evts,
		EventSize:  eventSize,
		Items:      items,
		ItemInputs: itemInputs,
		Keys:       RecordKeysForCreate(cs.Metadata.ID, cs.Metadata.Config.Idempotency),
	}, nil
}

func migrateStateToRecordReq(st statev2.MigrateState) (rootstatestore.CreateRecordReq, error) {
	evts, eventSize, err := normalizeEvents(st.Events)
	if err != nil {
		return rootstatestore.CreateRecordReq{}, err
	}
	rm, err := encodeRecordMeta(st.Metadata)
	if err != nil {
		return rootstatestore.CreateRecordReq{}, err
	}
	mailboxWaits, err := inboxWaitSetToMailboxWaitSet(st.InboxWaits)
	if err != nil {
		return rootstatestore.CreateRecordReq{}, err
	}

	// Build Items in Stack order first, followed by any remaining step keys
	// sorted deterministically.
	var items []rootstatestore.KeyedBlob
	if len(st.Steps) > 0 {
		items = make([]rootstatestore.KeyedBlob, 0, len(st.Steps))
		seen := make(map[string]struct{}, len(st.Steps))
		for _, sid := range st.Stack {
			if raw, ok := st.Steps[sid]; ok {
				if _, dup := seen[sid]; dup {
					continue
				}
				seen[sid] = struct{}{}
				items = append(items, rootstatestore.KeyedBlob{
					ID:   sid,
					Data: raw,
					Tag:  extractInboxTag(raw),
				})
			}
		}
		if len(seen) < len(st.Steps) {
			extra := make([]string, 0, len(st.Steps)-len(seen))
			for sid := range st.Steps {
				if _, ok := seen[sid]; !ok {
					extra = append(extra, sid)
				}
			}
			sort.Strings(extra)
			for _, sid := range extra {
				raw := st.Steps[sid]
				items = append(items, rootstatestore.KeyedBlob{
					ID:   sid,
					Data: raw,
					Tag:  extractInboxTag(raw),
				})
			}
		}
	}

	var itemInputs []rootstatestore.KeyedBlob
	if len(st.StepInputs) > 0 {
		keys := make([]string, 0, len(st.StepInputs))
		for k := range st.StepInputs {
			keys = append(keys, k)
		}
		sort.Strings(keys)
		itemInputs = make([]rootstatestore.KeyedBlob, len(keys))
		for i, k := range keys {
			itemInputs[i] = rootstatestore.KeyedBlob{
				ID:   k,
				Data: st.StepInputs[k],
			}
		}
	}

	return rootstatestore.CreateRecordReq{
		ID:              st.Metadata.ID.RunID,
		Meta:            rm,
		Events:          evts,
		EventSize:       eventSize,
		Items:           items,
		ItemInputs:      itemInputs,
		Order:           st.Stack,
		Pending:         st.PendingSteps,
		SubRecords:      defersMapToSubRecords(st.Defers),
		MailboxWaits:    mailboxWaits,
		Keys:            RecordKeysForCreate(st.Metadata.ID, st.Metadata.Config.Idempotency),
		ReplaceIfExists: true,
	}, nil
}

func sectionsToState(sec rootstatestore.RecordSections) (statev2.State, error) {
	md, err := decodeRecordMeta(sec.Meta, sec.Order, false)
	if err != nil {
		return statev2.State{}, err
	}
	var steps map[string]json.RawMessage
	if sec.Items != nil {
		steps = byteMapToRawMessageMap(sec.Items)
	}
	return statev2.State{
		Metadata: md,
		Events:   bytesToRawMessages(sec.Events),
		Steps:    steps,
	}, nil
}

func sectionsToExecutionState(sec rootstatestore.RecordSections, mask rootstatestore.SectionMask) (ExecutionState, error) {
	es := ExecutionState{
		RunLSN: sec.RunLSN,
	}
	if mask&rootstatestore.SectionMeta != 0 {
		var order []string
		if mask&rootstatestore.SectionOrder != 0 {
			order = sec.Order
		}
		md, err := decodeRecordMeta(sec.Meta, order, false)
		if err != nil {
			return ExecutionState{}, err
		}
		es.Metadata = md
	}
	if mask&rootstatestore.SectionEvents != 0 {
		es.Events = bytesToRawMessages(sec.Events)
	}
	if mask&rootstatestore.SectionItems != 0 {
		es.Steps = byteMapToRawMessageMap(sec.Items)
	}
	if mask&rootstatestore.SectionItemInputs != 0 {
		es.StepInputs = byteMapToRawMessageMap(sec.ItemInputs)
	}
	if mask&rootstatestore.SectionOrder != 0 {
		es.Stack = sec.Order
	}
	if mask&rootstatestore.SectionPending != 0 {
		es.Pending = sec.Pending
	}
	if mask&rootstatestore.SectionSubRecordsMeta != 0 {
		out := make(map[string]rootstatestore.SubRecordMeta, len(sec.SubRecordsMeta))
		for _, sm := range sec.SubRecordsMeta {
			out[sm.Key] = sm
		}
		es.SubRecordsMeta = out
	}
	if mask&rootstatestore.SectionMailboxWaits != 0 {
		es.MailboxWaits = sec.MailboxWaits
	}
	return es, nil
}

// cloneMetadata returns a deep-cloned Metadata with Config initialized via
// statev2.InitConfig so callers invoking Config.EventID() never panic.
func cloneMetadata(md statev2.Metadata) statev2.Metadata {
	out := statev2.Metadata{
		ID: md.ID,
		Metrics: statev2.RunMetrics{
			StateSize:          md.Metrics.StateSize,
			EventSize:          md.Metrics.EventSize,
			StepCount:          md.Metrics.StepCount,
			MetadataSize:       md.Metrics.MetadataSize,
			MetadataSizeLoaded: md.Metrics.MetadataSizeLoaded,
		},
	}
	if md.Stack != nil {
		out.Stack = append([]string{}, md.Stack...)
	}
	cfg := statev2.Config{
		FunctionVersion: md.Config.FunctionVersion,
		SpanID:          md.Config.SpanID,
		StartedAt:       md.Config.StartedAt,
		ScheduledAt:     md.Config.ScheduledAt,
		RequestVersion:  md.Config.RequestVersion,
		Idempotency:     md.Config.Idempotency,
		HasAI:           md.Config.HasAI,
		ForceStepPlan:   md.Config.ForceStepPlan,
	}
	if md.Config.BatchID != nil {
		b := *md.Config.BatchID
		cfg.BatchID = &b
	}
	if md.Config.EventIDs != nil {
		cfg.EventIDs = append([]ulid.ULID{}, md.Config.EventIDs...)
	}
	if md.Config.ReplayID != nil {
		r := *md.Config.ReplayID
		cfg.ReplayID = &r
	}
	if md.Config.OriginalRunID != nil {
		o := *md.Config.OriginalRunID
		cfg.OriginalRunID = &o
	}
	if md.Config.PriorityFactor != nil {
		p := *md.Config.PriorityFactor
		cfg.PriorityFactor = &p
	}
	if md.Config.CustomConcurrencyKeys != nil {
		cfg.CustomConcurrencyKeys = append([]statev2.CustomConcurrency{}, md.Config.CustomConcurrencyKeys...)
	}
	if md.Config.Semaphores != nil {
		cfg.Semaphores = append(md.Config.Semaphores[:0:0], md.Config.Semaphores...)
	}
	if md.Config.Context != nil {
		if raw, err := json.Marshal(md.Config.Context); err == nil {
			var cp map[string]any
			if err := json.Unmarshal(raw, &cp); err == nil {
				cfg.Context = cp
			}
		}
	}
	statev2.InitConfig(&cfg)
	out.Config = cfg
	return out
}

// tombstoneState returns a cloned Metadata with ID.RunID set to origRunID and
// Config initialized via statev2.InitConfig so callers invoking Config.EventID()
// on ErrIdentifierTombstone never panic.
func tombstoneState(md statev2.Metadata, origRunID ulid.ULID) statev2.State {
	out := cloneMetadata(md)
	if origRunID != (ulid.ULID{}) {
		out.ID.RunID = origRunID
	}
	return statev2.State{Metadata: out}
}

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
