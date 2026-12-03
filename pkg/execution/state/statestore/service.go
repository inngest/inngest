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
)

type backend interface {
	Create(ctx context.Context, s statev2.CreateState, keys rootstatestore.RecordKeys, itemTags map[string]string) (statev2.State, error)
	Delete(ctx context.Context, id statev2.ID, opts ...statev2.DeleteOption) error
	Exists(ctx context.Context, id statev2.ID) (bool, error)
	UpdateMetadata(ctx context.Context, id statev2.ID, config statev2.MutableConfig) error
	SaveStep(ctx context.Context, id statev2.ID, stepID string, data []byte, metaSizeDelta int64, itemTag string) (bool, error)
	SavePending(ctx context.Context, id statev2.ID, pending []string) error
	Migrate(ctx context.Context, s statev2.MigrateState, keys rootstatestore.RecordKeys, subRecords []rootstatestore.SubRecord, mailboxWaits rootstatestore.MailboxWaitSet, itemTags map[string]string) error
	SaveMailboxItem(ctx context.Context, id statev2.ID, req rootstatestore.MailboxAppendReq) (*rootstatestore.MailboxWake, error)
	RecordMailboxWait(ctx context.Context, id statev2.ID, wait rootstatestore.MailboxWait) (*rootstatestore.MailboxWake, error)
	TimeoutMailboxWait(ctx context.Context, id statev2.ID, mailbox string, waitID string, data []byte) (*rootstatestore.MailboxWake, error)
	CloseMailbox(ctx context.Context, id statev2.ID, closing rootstatestore.MailboxClose) (*rootstatestore.MailboxWake, bool, error)
	DeleteMailboxWait(ctx context.Context, id statev2.ID, mailbox string, waitID string) error
	LoadMailboxWaits(ctx context.Context, id statev2.ID) (rootstatestore.MailboxWaitSet, error)
	PutSubRecord(ctx context.Context, id statev2.ID, req rootstatestore.PutSubRecordReq) error
	SetSubRecordStatus(ctx context.Context, id statev2.ID, key string, status uint8, dropPayload bool) error
	LoadMetadata(ctx context.Context, id statev2.ID, opts ...statev2.LoadMetadataOption) (statev2.Metadata, error)
	LoadEvents(ctx context.Context, id statev2.ID) ([]json.RawMessage, error)
	LoadSteps(ctx context.Context, id statev2.ID) (map[string]json.RawMessage, error)
	LoadStepInputs(ctx context.Context, id statev2.ID) (map[string]json.RawMessage, error)
	LoadStepsWithIDs(ctx context.Context, id statev2.ID, stepIDs []string) (map[string]json.RawMessage, error)
	LoadStack(ctx context.Context, id statev2.ID) ([]string, error)
	LoadPending(ctx context.Context, id statev2.ID) ([]string, error)
	LoadState(ctx context.Context, id statev2.ID) (statev2.State, error)
	LoadSubRecords(ctx context.Context, id statev2.ID) (map[string]rootstatestore.SubRecord, error)
	LoadSubRecordsMeta(ctx context.Context, id statev2.ID) (map[string]rootstatestore.SubRecordMeta, error)
	IncrementMetadataSize(ctx context.Context, id statev2.ID, delta int) error
}

// Option configures a Service.
type Option func(*Service)

// WithPauseDeleter attaches a PauseDeleter invoked after a non-migration Delete
// succeeds.
func WithPauseDeleter(pd state.PauseDeleter) Option {
	return func(s *Service) { s.pauseDeleter = pd }
}

// Service adapts a statestore cluster Client or single-node Engine to
// execution statev2.RunService and its optional extensions.
type Service struct {
	b            backend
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
		b:      client,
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
		b:   eng,
		eng: eng,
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

// ResourceStats delegates to the underlying backend if it implements
// sys.ConservationReporter.
func (s *Service) ResourceStats() sys.ResourceStats {
	if cr, ok := s.b.(sys.ConservationReporter); ok {
		return cr.ResourceStats()
	}
	return sys.ResourceStats{}
}

// LoadExecutionState fetches a masked composite execution-state snapshot.
func (s *Service) LoadExecutionState(ctx context.Context, id statev2.ID, mask cluster.ExecutionStateMask) (cluster.ExecutionState, error) {
	if s.client != nil {
		es, err := s.client.LoadExecutionState(ctx, id, mask)
		return es, mapRunNotFoundError(err)
	}
	if s.eng != nil {
		snap, err := s.eng.LoadExecutionStateRaw(ctx, id, uint32(mask))
		if err != nil {
			return cluster.ExecutionState{}, mapRunNotFoundError(err)
		}
		return cluster.ExecutionState{
			RunLSN:         snap.RunLSN,
			Metadata:       snap.Metadata,
			Events:         snap.Events,
			Steps:          snap.Steps,
			StepInputs:     snap.StepInputs,
			Stack:          snap.Stack,
			Pending:        snap.Pending,
			SubRecordsMeta: snap.SubRecordsMeta,
			MailboxWaits:   snap.MailboxWaits,
		}, nil
	}
	return cluster.ExecutionState{}, errors.New("statestore: backend does not support LoadExecutionState")
}

func (s *Service) Create(ctx context.Context, st statev2.CreateState) (statev2.State, error) {
	keys := RecordKeysForCreate(st.Metadata.ID, st.Metadata.Config.Idempotency)
	itemTags := extractCreateItemTags(st.Steps)
	res, err := s.b.Create(ctx, st, keys, itemTags)
	return res, mapCreateError(err)
}

func (s *Service) Delete(ctx context.Context, id statev2.ID, opts ...statev2.DeleteOption) error {
	if err := s.b.Delete(ctx, id, opts...); err != nil {
		return mapRunNotFoundError(err)
	}
	dopts := statev2.ApplyDeleteOpts(opts)
	if !dopts.IsMigration && s.pauseDeleter != nil {
		return s.pauseDeleter.DeletePausesForRun(ctx, id.RunID, id.Tenant.EnvID)
	}
	return nil
}

func (s *Service) Exists(ctx context.Context, id statev2.ID) (bool, error) {
	ok, err := s.b.Exists(ctx, id)
	return ok, mapRunNotFoundError(err)
}

func (s *Service) UpdateMetadata(ctx context.Context, id statev2.ID, config statev2.MutableConfig) error {
	return mapRunNotFoundError(s.b.UpdateMetadata(ctx, id, config))
}

func (s *Service) SaveStep(ctx context.Context, id statev2.ID, stepID string, data []byte) (bool, error) {
	metaDelta := int64(state.MetadataSizeDeltaFromContext(ctx))
	itemTag := extractInboxTag(data)
	hasPending, err := s.b.SaveStep(ctx, id, stepID, data, metaDelta, itemTag)
	return hasPending, mapSaveStepError(err)
}

func (s *Service) SavePending(ctx context.Context, id statev2.ID, pending []string) error {
	return mapRunNotFoundError(s.b.SavePending(ctx, id, pending))
}

func (s *Service) Migrate(ctx context.Context, st statev2.MigrateState) error {
	keys := RecordKeysForCreate(st.Metadata.ID, st.Metadata.Config.Idempotency)
	subRecords := defersMapToSubRecords(st.Defers)
	mailboxWaits, err := inboxWaitSetToMailboxWaitSet(st.InboxWaits)
	if err != nil {
		return err
	}
	itemTags := extractStepMapItemTags(st.Steps)
	clean := st
	clean.Defers = nil
	clean.InboxWaits = statev2.InboxWaitSet{}
	return mapCreateError(s.b.Migrate(ctx, clean, keys, subRecords, mailboxWaits, itemTags))
}

func (s *Service) LookupIdempotency(ctx context.Context, id statev2.ID, key string) (*statev2.IdempotencyEntry, error) {
	if key == "" {
		return nil, nil
	}
	localKey := ExplicitIdemKey(id.Tenant.AccountID, key)
	var (
		res rootstatestore.TTLKeyResult
		err error
	)
	if s.client != nil {
		var fb *rootstatestore.LocalKeyFallback
		if id.RunID != (ulid.ULID{}) {
			fb = &rootstatestore.LocalKeyFallback{
				RouteID: id.RunID,
				Key:     localKey,
			}
		}
		res, err = s.client.LookupKey(ctx, rootstatestore.GlobalKeyRef{
			Namespace: id.Tenant.AccountID.String(),
			Key:       key,
		}, fb)
	} else {
		res, err = s.eng.LookupLocalKey(ctx, localKey)
	}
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
	hasPending, err := s.b.SaveStep(ctx, id, p.DataKey, raw, 0, extractInboxTag(raw))
	switch {
	case err == nil:
		return state.ConsumePauseResult{DidConsume: true, HasPendingSteps: hasPending}, nil
	case errors.Is(err, rootstatestore.ErrIdempotentItem):
		return state.ConsumePauseResult{DidConsume: true, HasPendingSteps: hasPending}, nil
	case errors.Is(err, rootstatestore.ErrDuplicateItem):
		return state.ConsumePauseResult{DidConsume: false, HasPendingSteps: false}, nil
	default:
		return state.ConsumePauseResult{}, mapRunNotFoundError(err)
	}
}

func (s *Service) SaveInboxMessage(ctx context.Context, id statev2.ID, msg statev2.InboxMessage) (*statev2.InboxWake, error) {
	w, err := s.b.SaveMailboxItem(ctx, id, rootstatestore.MailboxAppendReq{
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
	w, err := s.b.RecordMailboxWait(ctx, id, mw)
	if err != nil {
		return nil, mapRunNotFoundError(err)
	}
	return mailboxWakeToInboxWake(w)
}

func (s *Service) TimeoutInboxWait(ctx context.Context, id statev2.ID, inbox string, waitID string, data []byte) (*statev2.InboxWake, error) {
	w, err := s.b.TimeoutMailboxWait(ctx, id, inbox, waitID, data)
	if err != nil {
		return nil, mapRunNotFoundError(err)
	}
	return mailboxWakeToInboxWake(w)
}

func (s *Service) CloseInbox(ctx context.Context, id statev2.ID, closing statev2.InboxClose) (*statev2.InboxWake, bool, error) {
	w, hasPending, err := s.b.CloseMailbox(ctx, id, rootstatestore.MailboxClose{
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
	return mapRunNotFoundError(s.b.DeleteMailboxWait(ctx, id, inbox, waitID))
}

func (s *Service) LoadInboxWaits(ctx context.Context, id statev2.ID) (statev2.InboxWaitSet, error) {
	ws, err := s.b.LoadMailboxWaits(ctx, id)
	if err != nil {
		return statev2.InboxWaitSet{}, mapRunNotFoundError(err)
	}
	return mailboxWaitSetToInboxWaitSet(ws)
}

func (s *Service) SaveDefer(ctx context.Context, id statev2.ID, d statev2.Defer) error {
	return mapSaveDeferError(s.b.PutSubRecord(ctx, id, rootstatestore.PutSubRecordReq{
		Record:           deferToSubRecord(d),
		MaxCount:         consts.MaxDefersPerRun,
		MaxAggPayload:    consts.MaxDeferInputAggregateSize,
		OverflowStatus:   uint8(enums.DeferStatusRejected),
		RejectOnOverflow: true,
	}))
}

func (s *Service) SetDeferStatus(ctx context.Context, id statev2.ID, hashedID string, status enums.DeferStatus) error {
	dropPayload := status == enums.DeferStatusAborted
	return mapSetDeferStatusError(s.b.SetSubRecordStatus(ctx, id, hashedID, uint8(status), dropPayload), hashedID)
}

func (s *Service) SaveRejectedDefer(ctx context.Context, id statev2.ID, fnSlug string, hashedID string) error {
	return mapSaveDeferError(s.b.PutSubRecord(ctx, id, rootstatestore.PutSubRecordReq{
		Record: rootstatestore.SubRecord{
			Key:    hashedID,
			Label:  fnSlug,
			Status: uint8(enums.DeferStatusRejected),
		},
		MaxCount: consts.MaxDefersPerRun,
	}))
}

func (s *Service) LoadMetadata(ctx context.Context, id statev2.ID, opts ...statev2.LoadMetadataOption) (statev2.Metadata, error) {
	md, err := s.b.LoadMetadata(ctx, id, opts...)
	return md, mapRunNotFoundError(err)
}

func (s *Service) LoadEvents(ctx context.Context, id statev2.ID) ([]json.RawMessage, error) {
	evts, err := s.b.LoadEvents(ctx, id)
	return evts, mapLoadEventsError(err)
}

func (s *Service) LoadSteps(ctx context.Context, id statev2.ID) (map[string]json.RawMessage, error) {
	steps, err := s.b.LoadSteps(ctx, id)
	return steps, mapRunNotFoundError(err)
}

func (s *Service) LoadStepInputs(ctx context.Context, id statev2.ID) (map[string]json.RawMessage, error) {
	inputs, err := s.b.LoadStepInputs(ctx, id)
	return inputs, mapRunNotFoundError(err)
}

func (s *Service) LoadStepsWithIDs(ctx context.Context, id statev2.ID, stepIDs []string) (map[string]json.RawMessage, error) {
	steps, err := s.b.LoadStepsWithIDs(ctx, id, stepIDs)
	return steps, mapRunNotFoundError(err)
}

func (s *Service) LoadStack(ctx context.Context, id statev2.ID) ([]string, error) {
	stack, err := s.b.LoadStack(ctx, id)
	return stack, mapRunNotFoundError(err)
}

func (s *Service) LoadPending(ctx context.Context, id statev2.ID) ([]string, error) {
	pending, err := s.b.LoadPending(ctx, id)
	return pending, mapRunNotFoundError(err)
}

func (s *Service) LoadState(ctx context.Context, id statev2.ID) (statev2.State, error) {
	st, err := s.b.LoadState(ctx, id)
	return st, mapRunNotFoundError(err)
}

func (s *Service) LoadDefers(ctx context.Context, id statev2.ID) (map[string]statev2.Defer, error) {
	subs, err := s.b.LoadSubRecords(ctx, id)
	if err != nil {
		return nil, mapRunNotFoundError(err)
	}
	out := make(map[string]statev2.Defer, len(subs))
	for k, sr := range subs {
		out[k] = subRecordToDefer(sr)
	}
	return out, nil
}

func (s *Service) LoadDefersMeta(ctx context.Context, id statev2.ID) (map[string]statev2.DeferMeta, error) {
	metas, err := s.b.LoadSubRecordsMeta(ctx, id)
	if err != nil {
		return nil, mapRunNotFoundError(err)
	}
	out := make(map[string]statev2.DeferMeta, len(metas))
	for k, sm := range metas {
		out[k] = subRecordMetaToDeferMeta(sm)
	}
	return out, nil
}

func (s *Service) ClaimFinalization(ctx context.Context, md statev2.Metadata) (statev2.FinalizationClaim, error) {
	key := ClaimKeyForMetadata(md)
	var (
		lease rootstatestore.Lease
		err   error
	)
	if s.client != nil {
		lease, err = s.client.AcquireLease(ctx, md.ID.RunID, key)
	} else {
		lease, err = s.eng.AcquireLease(ctx, key)
	}
	if err != nil {
		return statev2.FinalizationClaim{}, err
	}
	if !lease.Acquired {
		return statev2.NewFinalizationClaim(false, nil), nil
	}
	token := lease.Token
	routeID := md.ID.RunID
	return statev2.NewFinalizationClaim(true, func(relCtx context.Context) error {
		if s.client != nil {
			return s.client.ReleaseLease(relCtx, routeID, key, token)
		}
		return s.eng.ReleaseLease(relCtx, key, token)
	}), nil
}

func (s *Service) IncrementMetadataSize(ctx context.Context, id statev2.ID, delta int) error {
	return mapRunNotFoundError(s.b.IncrementMetadataSize(ctx, id, delta))
}
