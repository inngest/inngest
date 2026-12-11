package apiv2

import (
	"context"
	"errors"
	"fmt"

	"github.com/google/uuid"
	"github.com/inngest/inngest/pkg/domain"
	"github.com/inngest/inngest/pkg/execution/objects"
	"github.com/inngest/inngest/pkg/execution/state"
	"github.com/oklog/ulid/v2"
)

// ErrObjectRunStateGone means the run is gone, so its inbox snapshot is gone too.
var ErrObjectRunStateGone = errors.New("object run state is no longer available")

// ObjectInboxAuthResolver returns the account ID for the current request.
type ObjectInboxAuthResolver func(ctx context.Context) (accountID uuid.UUID, err error)

// StateObjectInboxProviderOptions configures NewStateObjectInboxProvider.
type StateObjectInboxProviderOptions struct {
	State       state.Manager
	ObjectInbox objects.InboxStore
	Auth        ObjectInboxAuthResolver
}

// NewStateObjectInboxProvider returns an ObjectInboxProvider that reads the run's
// metadata to find its tenant, and reads the snapshot and the events from
// objects.InboxStore.
func NewStateObjectInboxProvider(opts StateObjectInboxProviderOptions) ObjectInboxProvider {
	return &stateObjectInboxProvider{
		state:       opts.State,
		objectInbox: opts.ObjectInbox,
		auth:        opts.Auth,
	}
}

type stateObjectInboxProvider struct {
	state       state.Manager
	objectInbox objects.InboxStore
	auth        ObjectInboxAuthResolver
}

func (p *stateObjectInboxProvider) GetObjectInbox(ctx context.Context, runID ulid.ULID, inbox string, reqLimit int) ([]objects.InboxEvent, error) {
	accountID, err := p.auth(ctx)
	if err != nil {
		return nil, err
	}

	// only the metadata is read.  a full load reads every step output of the
	// run, and the SDK calls this on every request.
	md, err := p.state.Metadata(ctx, accountID, runID)
	if errors.Is(err, state.ErrRunNotFound) {
		return nil, fmt.Errorf("%w: %v", ErrObjectRunStateGone, err)
	}
	if err != nil {
		return nil, fmt.Errorf("error loading object run metadata: %w", err)
	}

	id := md.Identifier
	tenant := domain.NewTenant(id.AccountID, id.WorkspaceID)
	snap, err := p.objectInbox.LoadSnapshot(ctx, tenant, runID)
	if errors.Is(err, objects.ErrSnapshotNotFound) {
		return []objects.InboxEvent{}, nil
	}
	if err != nil {
		return nil, fmt.Errorf("error loading object inbox snapshot: %w", err)
	}

	mark, ok := snap.Inboxes[inbox]
	if !ok || mark.Count == 0 || mark.MaxSeq == 0 {
		return []objects.InboxEvent{}, nil
	}

	// Only events with arrival sequence <= mark.MaxSeq are returned, so a run
	// never gets an event that arrived after its first request.
	events, err := p.objectInbox.PeekUpTo(ctx, objects.Inbox{
		Tenant:   tenant,
		ObjectID: snap.ObjectID,
		Name:     inbox,
	}, mark.MaxSeq, reqLimit)
	if err != nil {
		return nil, fmt.Errorf("error reading object inbox: %w", err)
	}
	return events, nil
}
