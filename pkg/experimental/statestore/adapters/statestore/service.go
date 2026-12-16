package statestore

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"

	"github.com/inngest/inngest/pkg/consts"
	"github.com/inngest/inngest/pkg/enums"
	"github.com/inngest/inngest/pkg/execution/state"
	statev2 "github.com/inngest/inngest/pkg/execution/state/v2"
	rootstatestore "github.com/inngest/inngest/pkg/experimental/statestore"
	recordclient "github.com/inngest/inngest/pkg/experimental/statestore/clients/record"
	"github.com/inngest/inngest/pkg/experimental/statestore/cluster"
	"github.com/inngest/inngest/pkg/experimental/statestore/record"
	"github.com/inngest/inngest/pkg/experimental/statestore/record/engine"
	"github.com/inngest/inngest/pkg/experimental/statestore/sys"
	"github.com/oklog/ulid/v2"
)

var (
	_ statev2.RunService               = (*Service)(nil)
	_ statev2.FinalizationClaimAdapter = (*Service)(nil)
	_ statev2.MetadataSizeIncrementer  = (*Service)(nil)
	_ sys.ConservationReporter         = (*Service)(nil)
)

// Option configures a Service.
type Option func(*Service)

// WithPauseDeleter attaches a PauseDeleter invoked after a non-migration Delete
// succeeds.
func WithPauseDeleter(pd state.PauseDeleter) Option {
	return func(s *Service) { s.pauseDeleter = pd }
}

// Service maps execution state to the record store.  it uses a cluster client
// or a local record engine.
type Service struct {
	store        record.Store
	client       *cluster.Client
	eng          *engine.Engine
	pauseDeleter state.PauseDeleter
}

// New constructs a Service backed by a cluster Client.
func New(client *cluster.Client, opts ...Option) *Service {
	if client == nil {
		panic("statestore: nil cluster client")
	}
	s := &Service{
		store:  client,
		client: client,
	}
	for _, opt := range opts {
		if opt != nil {
			opt(s)
		}
	}
	return s
}

// NewEngineService constructs a Service backed directly by a single-node Engine.
func NewEngineService(eng *engine.Engine, opts ...Option) *Service {
	if eng == nil {
		panic("statestore: nil engine")
	}
	s := &Service{
		store: recordclient.NewLocal(eng),
		eng:   eng,
	}
	for _, opt := range opts {
		if opt != nil {
			opt(s)
		}
	}
	return s
}

// Client returns the underlying cluster Client, or nil if backed by an Engine.
func (s *Service) Client() *cluster.Client {
	return s.client
}

// Engine returns the underlying Engine, or nil if backed by a cluster Client.
func (s *Service) Engine() *engine.Engine {
	return s.eng
}

// ResourceStats delegates to the underlying store if it implements
// sys.ConservationReporter.
func (s *Service) ResourceStats() sys.ResourceStats {
	if cr, ok := s.store.(sys.ConservationReporter); ok {
		return cr.ResourceStats()
	}
	return sys.ResourceStats{}
}

func (s *Service) rpcContext(ctx context.Context, id statev2.ID) context.Context {
	if s.client == nil {
		return ctx
	}
	return cluster.WithAttribution(ctx, cluster.Attribution{
		AccountID:  id.Tenant.AccountID,
		FunctionID: id.FunctionID,
		AppID:      id.Tenant.AppID,
	})
}

// LoadExecutionState fetches a masked composite execution-state snapshot.
func (s *Service) LoadExecutionState(ctx context.Context, id statev2.ID, mask record.SectionMask) (ExecutionState, error) {
	sec, err := s.store.LoadSections(s.rpcContext(ctx, id), id.RunID, mask)
	if err != nil {
		return ExecutionState{}, mapRunNotFoundError(err)
	}
	return sectionsToExecutionState(sec, mask)
}

func (s *Service) Create(ctx context.Context, st statev2.CreateState) (statev2.State, error) {
	req, err := createStateToRecordReq(st)
	if err != nil {
		return statev2.State{}, err
	}
	sec, err := s.store.CreateRecord(s.rpcContext(ctx, st.Metadata.ID), req)
	if errors.Is(err, rootstatestore.ErrTombstoned) {
		return tombstoneState(st.Metadata, sec.TombstoneID), mapCreateError(err)
	}
	if errors.Is(err, rootstatestore.ErrAlreadyExists) {
		existing, decErr := sectionsToState(sec)
		if decErr != nil {
			return statev2.State{}, decErr
		}
		return existing, mapCreateError(err)
	}
	if err != nil {
		return statev2.State{}, mapCreateError(err)
	}
	return sectionsToState(sec)
}

func (s *Service) Delete(ctx context.Context, id statev2.ID, opts ...statev2.DeleteOption) error {
	dopts := statev2.ApplyDeleteOpts(opts)
	err := s.store.DeleteRecord(s.rpcContext(ctx, id), record.DeleteRecordReq{
		ID:         id.RunID,
		SkipOutbox: dopts.IsMigration,
	})
	if err != nil {
		return mapRunNotFoundError(err)
	}
	if !dopts.IsMigration && s.pauseDeleter != nil {
		return s.pauseDeleter.DeletePausesForRun(ctx, id.RunID, id.Tenant.EnvID)
	}
	return nil
}

func (s *Service) Exists(ctx context.Context, id statev2.ID) (bool, error) {
	ok, err := s.store.RecordExists(s.rpcContext(ctx, id), id.RunID)
	return ok, mapRunNotFoundError(err)
}

func (s *Service) UpdateMetadata(ctx context.Context, id statev2.ID, config statev2.MutableConfig) error {
	return mapRunNotFoundError(s.store.UpdateRecordMeta(s.rpcContext(ctx, id), id.RunID, mutableConfigToMetaPatch(config)))
}

func (s *Service) SaveStep(ctx context.Context, id statev2.ID, stepID string, data []byte) (bool, error) {
	res, err := s.store.AppendItem(s.rpcContext(ctx, id), record.AppendItemReq{
		ID:            id.RunID,
		ItemID:        stepID,
		Data:          data,
		Tag:           extractInboxTag(data),
		MetaSizeDelta: int64(state.MetadataSizeDeltaFromContext(ctx)),
	})
	return res.HasPending, mapSaveStepError(err)
}

func (s *Service) SavePending(ctx context.Context, id statev2.ID, pending []string) error {
	return mapRunNotFoundError(s.store.SetPending(s.rpcContext(ctx, id), id.RunID, pending))
}

func (s *Service) Migrate(ctx context.Context, st statev2.MigrateState) error {
	req, err := migrateStateToRecordReq(st)
	if err != nil {
		return err
	}
	_, err = s.store.CreateRecord(s.rpcContext(ctx, st.Metadata.ID), req)
	return mapCreateError(err)
}

func (s *Service) LookupIdempotency(ctx context.Context, id statev2.ID, key string) (*statev2.IdempotencyEntry, error) {
	if key == "" {
		return nil, nil
	}
	localKey := ExplicitIdemKey(id.Tenant.AccountID, key)
	var fb *record.LocalKeyFallback
	if s.eng != nil || id.RunID != (ulid.ULID{}) {
		fb = &record.LocalKeyFallback{
			RouteID: id.RunID,
			Key:     localKey,
		}
	}
	res, err := s.store.LookupKey(s.rpcContext(ctx, id), record.GlobalKeyRef{
		Namespace: id.Tenant.AccountID.String(),
		Key:       key,
	}, fb)
	if err != nil {
		return nil, err
	}
	switch res.Status {
	case record.TTLKeyExists:
		return &statev2.IdempotencyEntry{RunID: res.Value, IsTombstone: false}, nil
	case record.TTLKeyTombstone:
		return &statev2.IdempotencyEntry{RunID: res.Value, IsTombstone: true}, nil
	default:
		return nil, nil
	}
}

func (s *Service) ConsumePause(ctx context.Context, p state.Pause, opts state.ConsumePauseOpts) (state.ConsumePauseResult, error) {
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
			return state.ConsumePauseResult{}, fmt.Errorf("statestore: marshal pause data: %w", err)
		}
	}
	res, err := s.store.AppendItem(s.rpcContext(ctx, id), record.AppendItemReq{
		ID:     id.RunID,
		ItemID: p.DataKey,
		Data:   raw,
		Tag:    extractInboxTag(raw),
	})
	switch {
	case err == nil:
		return state.ConsumePauseResult{DidConsume: true, HasPendingSteps: res.HasPending}, nil
	case errors.Is(err, rootstatestore.ErrIdempotentItem):
		return state.ConsumePauseResult{DidConsume: true, HasPendingSteps: res.HasPending}, nil
	case errors.Is(err, rootstatestore.ErrDuplicateItem):
		return state.ConsumePauseResult{DidConsume: false, HasPendingSteps: false}, nil
	default:
		return state.ConsumePauseResult{}, mapRunNotFoundError(err)
	}
}

func (s *Service) SaveInboxMessage(ctx context.Context, id statev2.ID, msg statev2.InboxMessage) (*statev2.InboxWake, error) {
	w, err := s.store.SaveMailboxItem(s.rpcContext(ctx, id), id.RunID, record.MailboxAppendReq{
		Mailbox:      msg.Inbox,
		ItemID:       msg.StepID,
		Value:        msg.Value,
		ItemTag:      extractInboxTag(msg.Value),
		MaxItems:     msg.MaxSteps,
		MaxStateSize: msg.MaxStateSize,
	})
	if err != nil {
		return nil, mapSaveInboxMessageError(err)
	}
	return mailboxWakeToInboxWake(w)
}

func (s *Service) RecordInboxWait(ctx context.Context, id statev2.ID, wait statev2.InboxWait) (*statev2.InboxWake, error) {
	mw, err := inboxWaitToMailboxWait(wait)
	if err != nil {
		return nil, err
	}
	w, err := s.store.RecordMailboxWait(s.rpcContext(ctx, id), id.RunID, mw)
	if err != nil {
		return nil, mapRunNotFoundError(err)
	}
	return mailboxWakeToInboxWake(w)
}

func (s *Service) TimeoutInboxWait(ctx context.Context, id statev2.ID, inbox string, waitID string, data []byte) (*statev2.InboxWake, error) {
	w, err := s.store.TimeoutMailboxWait(s.rpcContext(ctx, id), id.RunID, inbox, waitID, data)
	if err != nil {
		return nil, mapRunNotFoundError(err)
	}
	return mailboxWakeToInboxWake(w)
}

func (s *Service) CloseInbox(ctx context.Context, id statev2.ID, closing statev2.InboxClose) (*statev2.InboxWake, bool, error) {
	w, hasPending, err := s.store.CloseMailbox(s.rpcContext(ctx, id), id.RunID, record.MailboxClose{
		Mailbox: closing.Inbox,
		ItemID:  closing.StepID,
	})
	if err != nil {
		return nil, false, mapRunNotFoundError(err)
	}
	iw, err := mailboxWakeToInboxWake(w)
	if err != nil {
		return nil, false, err
	}
	return iw, hasPending, nil
}

func (s *Service) DeleteInboxWait(ctx context.Context, id statev2.ID, inbox string, waitID string) error {
	return mapRunNotFoundError(s.store.DeleteMailboxWait(s.rpcContext(ctx, id), id.RunID, inbox, waitID))
}

func (s *Service) LoadInboxWaits(ctx context.Context, id statev2.ID) (statev2.InboxWaitSet, error) {
	sec, err := s.store.LoadSections(s.rpcContext(ctx, id), id.RunID, record.SectionMailboxWaits)
	if errors.Is(err, rootstatestore.ErrNotFound) {
		return statev2.InboxWaitSet{}, nil
	}
	if err != nil {
		return statev2.InboxWaitSet{}, mapRunNotFoundError(err)
	}
	return mailboxWaitSetToInboxWaitSet(sec.MailboxWaits)
}

func (s *Service) SaveDefer(ctx context.Context, id statev2.ID, d statev2.Defer) error {
	return mapSaveDeferError(s.store.PutSubRecord(s.rpcContext(ctx, id), id.RunID, record.PutSubRecordReq{
		Record:           deferToSubRecord(d),
		MaxCount:         consts.MaxDefersPerRun,
		MaxAggPayload:    consts.MaxDeferInputAggregateSize,
		OverflowStatus:   uint8(enums.DeferStatusRejected),
		RejectOnOverflow: true,
	}))
}

func (s *Service) SetDeferStatus(ctx context.Context, id statev2.ID, hashedID string, status enums.DeferStatus) error {
	dropPayload := status == enums.DeferStatusAborted
	return mapSetDeferStatusError(s.store.SetSubRecordStatus(s.rpcContext(ctx, id), id.RunID, hashedID, uint8(status), dropPayload), hashedID)
}

func (s *Service) SaveRejectedDefer(ctx context.Context, id statev2.ID, fnSlug string, hashedID string) error {
	return mapSaveDeferError(s.store.PutSubRecord(s.rpcContext(ctx, id), id.RunID, record.PutSubRecordReq{
		Record: record.SubRecord{
			Key:    hashedID,
			Label:  fnSlug,
			Status: uint8(enums.DeferStatusRejected),
		},
		MaxCount: consts.MaxDefersPerRun,
	}))
}

func (s *Service) LoadMetadata(ctx context.Context, id statev2.ID, opts ...statev2.LoadMetadataOption) (statev2.Metadata, error) {
	lopts := statev2.ApplyLoadMetadataOpts(opts)
	mask := record.SectionMeta | record.SectionOrder
	if lopts.OmitStackAndStepMetrics {
		mask = record.SectionMeta
	}
	sec, err := s.store.LoadSections(s.rpcContext(ctx, id), id.RunID, mask)
	if err != nil {
		return statev2.Metadata{}, mapRunNotFoundError(err)
	}
	return decodeRecordMeta(sec.Meta, sec.Order, lopts.OmitStackAndStepMetrics)
}

func (s *Service) LoadEvents(ctx context.Context, id statev2.ID) ([]json.RawMessage, error) {
	sec, err := s.store.LoadSections(s.rpcContext(ctx, id), id.RunID, record.SectionEvents)
	if err != nil {
		return nil, mapLoadEventsError(err)
	}
	return bytesToRawMessages(sec.Events), nil
}

func (s *Service) LoadSteps(ctx context.Context, id statev2.ID) (map[string]json.RawMessage, error) {
	sec, err := s.store.LoadSections(s.rpcContext(ctx, id), id.RunID, record.SectionItems)
	if errors.Is(err, rootstatestore.ErrNotFound) {
		return map[string]json.RawMessage{}, nil
	}
	if err != nil {
		return nil, mapRunNotFoundError(err)
	}
	return byteMapToRawMessageMap(sec.Items), nil
}

func (s *Service) LoadStepInputs(ctx context.Context, id statev2.ID) (map[string]json.RawMessage, error) {
	sec, err := s.store.LoadSections(s.rpcContext(ctx, id), id.RunID, record.SectionItemInputs)
	if errors.Is(err, rootstatestore.ErrNotFound) {
		return map[string]json.RawMessage{}, nil
	}
	if err != nil {
		return nil, mapRunNotFoundError(err)
	}
	return byteMapToRawMessageMap(sec.ItemInputs), nil
}

func (s *Service) LoadStepsWithIDs(ctx context.Context, id statev2.ID, stepIDs []string) (map[string]json.RawMessage, error) {
	items, err := s.store.LoadItemsByID(s.rpcContext(ctx, id), id.RunID, stepIDs)
	if err != nil {
		return nil, mapRunNotFoundError(err)
	}
	return byteMapToRawMessageMap(items), nil
}

func (s *Service) LoadStack(ctx context.Context, id statev2.ID) ([]string, error) {
	sec, err := s.store.LoadSections(s.rpcContext(ctx, id), id.RunID, record.SectionOrder)
	if errors.Is(err, rootstatestore.ErrNotFound) {
		return []string{}, nil
	}
	if err != nil {
		return nil, mapRunNotFoundError(err)
	}
	if sec.Order == nil {
		return []string{}, nil
	}
	return sec.Order, nil
}

func (s *Service) LoadPending(ctx context.Context, id statev2.ID) ([]string, error) {
	sec, err := s.store.LoadSections(s.rpcContext(ctx, id), id.RunID, record.SectionPending)
	if errors.Is(err, rootstatestore.ErrNotFound) {
		return []string{}, nil
	}
	if err != nil {
		return nil, mapRunNotFoundError(err)
	}
	if sec.Pending == nil {
		return []string{}, nil
	}
	return sec.Pending, nil
}

func (s *Service) LoadState(ctx context.Context, id statev2.ID) (statev2.State, error) {
	sec, err := s.store.LoadSections(
		s.rpcContext(ctx, id),
		id.RunID,
		record.SectionMeta|record.SectionEvents|record.SectionItems|record.SectionOrder,
	)
	if err != nil {
		return statev2.State{}, mapRunNotFoundError(err)
	}
	return sectionsToState(sec)
}

func (s *Service) LoadDefers(ctx context.Context, id statev2.ID) (map[string]statev2.Defer, error) {
	sec, err := s.store.LoadSections(s.rpcContext(ctx, id), id.RunID, record.SectionSubRecords)
	if errors.Is(err, rootstatestore.ErrNotFound) {
		return map[string]statev2.Defer{}, nil
	}
	if err != nil {
		return nil, mapRunNotFoundError(err)
	}
	out := make(map[string]statev2.Defer, len(sec.SubRecords))
	for _, sr := range sec.SubRecords {
		out[sr.Key] = subRecordToDefer(sr)
	}
	return out, nil
}

func (s *Service) LoadDefersMeta(ctx context.Context, id statev2.ID) (map[string]statev2.DeferMeta, error) {
	sec, err := s.store.LoadSections(s.rpcContext(ctx, id), id.RunID, record.SectionSubRecordsMeta)
	if errors.Is(err, rootstatestore.ErrNotFound) {
		return map[string]statev2.DeferMeta{}, nil
	}
	if err != nil {
		return nil, mapRunNotFoundError(err)
	}
	out := make(map[string]statev2.DeferMeta, len(sec.SubRecordsMeta))
	for _, sm := range sec.SubRecordsMeta {
		out[sm.Key] = subRecordMetaToDeferMeta(sm)
	}
	return out, nil
}

// ClaimFinalization is a documented no-op retained so *Service continues to
// satisfy statev2.FinalizationClaimAdapter. Finalization is at-least-once and
// durable per-run claim leases (claimStore/auxSpill) were removed from the Run
// engine to eliminate off-heap memory bloat and WAL checkpoint complexity.
func (s *Service) ClaimFinalization(_ context.Context, _ statev2.Metadata) (statev2.FinalizationClaim, error) {
	return statev2.NewFinalizationClaim(true, func(context.Context) error { return nil }), nil
}

func (s *Service) IncrementMetadataSize(ctx context.Context, id statev2.ID, delta int) error {
	return mapRunNotFoundError(s.store.IncrementMetaSize(s.rpcContext(ctx, id), id.RunID, int64(delta)))
}
