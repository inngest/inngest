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
	rootstatestore "github.com/inngest/inngest/pkg/statestore"
	"github.com/inngest/inngest/pkg/statestore/cluster"
	"github.com/inngest/inngest/pkg/statestore/engine"
	"github.com/inngest/inngest/pkg/statestore/sys"
	"github.com/oklog/ulid/v2"
)

var (
	_ statev2.RunService               = (*Service)(nil)
	_ statev2.FinalizationClaimAdapter = (*Service)(nil)
	_ statev2.MetadataSizeIncrementer  = (*Service)(nil)
	_ sys.ConservationReporter         = (*Service)(nil)
	_ rootstatestore.Store             = (*engineStoreAdapter)(nil)
)

// engineStoreAdapter wraps a single-node *engine.Engine to satisfy
// rootstatestore.Store (ignoring cluster routeIDs and using local TTL key
// lookups).
type engineStoreAdapter struct {
	*engine.Engine
}

func (a *engineStoreAdapter) AcquireLease(ctx context.Context, _ ulid.ULID, key rootstatestore.Key128) (rootstatestore.Lease, error) {
	return a.Engine.AcquireLease(ctx, key)
}

func (a *engineStoreAdapter) ReleaseLease(ctx context.Context, _ ulid.ULID, key rootstatestore.Key128, token uint64) error {
	return a.Engine.ReleaseLease(ctx, key, token)
}

func (a *engineStoreAdapter) LookupKey(ctx context.Context, _ rootstatestore.GlobalKeyRef, fallback *rootstatestore.LocalKeyFallback) (rootstatestore.TTLKeyResult, error) {
	if fallback == nil {
		return rootstatestore.TTLKeyResult{Status: rootstatestore.TTLKeyNotFound}, nil
	}
	return a.Engine.LookupLocalKey(ctx, fallback.Key)
}

// Option configures a Service.
type Option func(*Service)

// WithPauseDeleter attaches a PauseDeleter invoked after a non-migration Delete
// succeeds.
func WithPauseDeleter(pd state.PauseDeleter) Option {
	return func(s *Service) { s.pauseDeleter = pd }
}

// Service adapts a statestore.Store (cluster Client or single-node Engine) to
// execution statev2.RunService and its optional extensions.
type Service struct {
	store        rootstatestore.Store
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
		store: &engineStoreAdapter{Engine: eng},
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

// LoadExecutionState fetches a masked composite execution-state snapshot.
func (s *Service) LoadExecutionState(ctx context.Context, id statev2.ID, mask rootstatestore.SectionMask) (ExecutionState, error) {
	sec, err := s.store.LoadSections(ctx, id.RunID, mask)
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
	sec, err := s.store.CreateRecord(ctx, req)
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
	err := s.store.DeleteRecord(ctx, rootstatestore.DeleteRecordReq{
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
	ok, err := s.store.RecordExists(ctx, id.RunID)
	return ok, mapRunNotFoundError(err)
}

func (s *Service) UpdateMetadata(ctx context.Context, id statev2.ID, config statev2.MutableConfig) error {
	return mapRunNotFoundError(s.store.UpdateRecordMeta(ctx, id.RunID, mutableConfigToMetaPatch(config)))
}

func (s *Service) SaveStep(ctx context.Context, id statev2.ID, stepID string, data []byte) (bool, error) {
	res, err := s.store.AppendItem(ctx, rootstatestore.AppendItemReq{
		ID:            id.RunID,
		ItemID:        stepID,
		Data:          data,
		Tag:           extractInboxTag(data),
		MetaSizeDelta: int64(state.MetadataSizeDeltaFromContext(ctx)),
	})
	return res.HasPending, mapSaveStepError(err)
}

func (s *Service) SavePending(ctx context.Context, id statev2.ID, pending []string) error {
	return mapRunNotFoundError(s.store.SetPending(ctx, id.RunID, pending))
}

func (s *Service) Migrate(ctx context.Context, st statev2.MigrateState) error {
	req, err := migrateStateToRecordReq(st)
	if err != nil {
		return err
	}
	_, err = s.store.CreateRecord(ctx, req)
	return mapCreateError(err)
}

func (s *Service) LookupIdempotency(ctx context.Context, id statev2.ID, key string) (*statev2.IdempotencyEntry, error) {
	if key == "" {
		return nil, nil
	}
	localKey := ExplicitIdemKey(id.Tenant.AccountID, key)
	var fb *rootstatestore.LocalKeyFallback
	if s.eng != nil || id.RunID != (ulid.ULID{}) {
		fb = &rootstatestore.LocalKeyFallback{
			RouteID: id.RunID,
			Key:     localKey,
		}
	}
	res, err := s.store.LookupKey(ctx, rootstatestore.GlobalKeyRef{
		Namespace: id.Tenant.AccountID.String(),
		Key:       key,
	}, fb)
	if err != nil {
		return nil, err
	}
	switch res.Status {
	case rootstatestore.TTLKeyExists:
		return &statev2.IdempotencyEntry{RunID: res.Value, IsTombstone: false}, nil
	case rootstatestore.TTLKeyTombstone:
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
	res, err := s.store.AppendItem(ctx, rootstatestore.AppendItemReq{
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
	w, err := s.store.SaveMailboxItem(ctx, id.RunID, rootstatestore.MailboxAppendReq{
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
	w, err := s.store.RecordMailboxWait(ctx, id.RunID, mw)
	if err != nil {
		return nil, mapRunNotFoundError(err)
	}
	return mailboxWakeToInboxWake(w)
}

func (s *Service) TimeoutInboxWait(ctx context.Context, id statev2.ID, inbox string, waitID string, data []byte) (*statev2.InboxWake, error) {
	w, err := s.store.TimeoutMailboxWait(ctx, id.RunID, inbox, waitID, data)
	if err != nil {
		return nil, mapRunNotFoundError(err)
	}
	return mailboxWakeToInboxWake(w)
}

func (s *Service) CloseInbox(ctx context.Context, id statev2.ID, closing statev2.InboxClose) (*statev2.InboxWake, bool, error) {
	w, hasPending, err := s.store.CloseMailbox(ctx, id.RunID, rootstatestore.MailboxClose{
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
	return mapRunNotFoundError(s.store.DeleteMailboxWait(ctx, id.RunID, inbox, waitID))
}

func (s *Service) LoadInboxWaits(ctx context.Context, id statev2.ID) (statev2.InboxWaitSet, error) {
	sec, err := s.store.LoadSections(ctx, id.RunID, rootstatestore.SectionMailboxWaits)
	if errors.Is(err, rootstatestore.ErrNotFound) {
		return statev2.InboxWaitSet{}, nil
	}
	if err != nil {
		return statev2.InboxWaitSet{}, mapRunNotFoundError(err)
	}
	return mailboxWaitSetToInboxWaitSet(sec.MailboxWaits)
}

func (s *Service) SaveDefer(ctx context.Context, id statev2.ID, d statev2.Defer) error {
	return mapSaveDeferError(s.store.PutSubRecord(ctx, id.RunID, rootstatestore.PutSubRecordReq{
		Record:           deferToSubRecord(d),
		MaxCount:         consts.MaxDefersPerRun,
		MaxAggPayload:    consts.MaxDeferInputAggregateSize,
		OverflowStatus:   uint8(enums.DeferStatusRejected),
		RejectOnOverflow: true,
	}))
}

func (s *Service) SetDeferStatus(ctx context.Context, id statev2.ID, hashedID string, status enums.DeferStatus) error {
	dropPayload := status == enums.DeferStatusAborted
	return mapSetDeferStatusError(s.store.SetSubRecordStatus(ctx, id.RunID, hashedID, uint8(status), dropPayload), hashedID)
}

func (s *Service) SaveRejectedDefer(ctx context.Context, id statev2.ID, fnSlug string, hashedID string) error {
	return mapSaveDeferError(s.store.PutSubRecord(ctx, id.RunID, rootstatestore.PutSubRecordReq{
		Record: rootstatestore.SubRecord{
			Key:    hashedID,
			Label:  fnSlug,
			Status: uint8(enums.DeferStatusRejected),
		},
		MaxCount: consts.MaxDefersPerRun,
	}))
}

func (s *Service) LoadMetadata(ctx context.Context, id statev2.ID, opts ...statev2.LoadMetadataOption) (statev2.Metadata, error) {
	lopts := statev2.ApplyLoadMetadataOpts(opts)
	mask := rootstatestore.SectionMeta | rootstatestore.SectionOrder
	if lopts.OmitStackAndStepMetrics {
		mask = rootstatestore.SectionMeta
	}
	sec, err := s.store.LoadSections(ctx, id.RunID, mask)
	if err != nil {
		return statev2.Metadata{}, mapRunNotFoundError(err)
	}
	return decodeRecordMeta(sec.Meta, sec.Order, lopts.OmitStackAndStepMetrics)
}

func (s *Service) LoadEvents(ctx context.Context, id statev2.ID) ([]json.RawMessage, error) {
	sec, err := s.store.LoadSections(ctx, id.RunID, rootstatestore.SectionEvents)
	if err != nil {
		return nil, mapLoadEventsError(err)
	}
	return bytesToRawMessages(sec.Events), nil
}

func (s *Service) LoadSteps(ctx context.Context, id statev2.ID) (map[string]json.RawMessage, error) {
	sec, err := s.store.LoadSections(ctx, id.RunID, rootstatestore.SectionItems)
	if errors.Is(err, rootstatestore.ErrNotFound) {
		return map[string]json.RawMessage{}, nil
	}
	if err != nil {
		return nil, mapRunNotFoundError(err)
	}
	return byteMapToRawMessageMap(sec.Items), nil
}

func (s *Service) LoadStepInputs(ctx context.Context, id statev2.ID) (map[string]json.RawMessage, error) {
	sec, err := s.store.LoadSections(ctx, id.RunID, rootstatestore.SectionItemInputs)
	if errors.Is(err, rootstatestore.ErrNotFound) {
		return map[string]json.RawMessage{}, nil
	}
	if err != nil {
		return nil, mapRunNotFoundError(err)
	}
	return byteMapToRawMessageMap(sec.ItemInputs), nil
}

func (s *Service) LoadStepsWithIDs(ctx context.Context, id statev2.ID, stepIDs []string) (map[string]json.RawMessage, error) {
	items, err := s.store.LoadItemsByID(ctx, id.RunID, stepIDs)
	if err != nil {
		return nil, mapRunNotFoundError(err)
	}
	return byteMapToRawMessageMap(items), nil
}

func (s *Service) LoadStack(ctx context.Context, id statev2.ID) ([]string, error) {
	sec, err := s.store.LoadSections(ctx, id.RunID, rootstatestore.SectionOrder)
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
	sec, err := s.store.LoadSections(ctx, id.RunID, rootstatestore.SectionPending)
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
		ctx,
		id.RunID,
		rootstatestore.SectionMeta|rootstatestore.SectionEvents|rootstatestore.SectionItems|rootstatestore.SectionOrder,
	)
	if err != nil {
		return statev2.State{}, mapRunNotFoundError(err)
	}
	return sectionsToState(sec)
}

func (s *Service) LoadDefers(ctx context.Context, id statev2.ID) (map[string]statev2.Defer, error) {
	sec, err := s.store.LoadSections(ctx, id.RunID, rootstatestore.SectionSubRecords)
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
	sec, err := s.store.LoadSections(ctx, id.RunID, rootstatestore.SectionSubRecordsMeta)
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

func (s *Service) ClaimFinalization(ctx context.Context, md statev2.Metadata) (statev2.FinalizationClaim, error) {
	key := ClaimKeyForMetadata(md)
	lease, err := s.store.AcquireLease(ctx, md.ID.RunID, key)
	if err != nil {
		return statev2.FinalizationClaim{}, err
	}
	if !lease.Acquired {
		return statev2.NewFinalizationClaim(false, nil), nil
	}
	token := lease.Token
	routeID := md.ID.RunID
	return statev2.NewFinalizationClaim(true, func(relCtx context.Context) error {
		return s.store.ReleaseLease(relCtx, routeID, key, token)
	}), nil
}

func (s *Service) IncrementMetadataSize(ctx context.Context, id statev2.ID, delta int) error {
	return mapRunNotFoundError(s.store.IncrementMetaSize(ctx, id.RunID, int64(delta)))
}
