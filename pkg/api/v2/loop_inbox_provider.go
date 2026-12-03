package apiv2

import (
	"context"
	"errors"
	"fmt"

	"github.com/google/uuid"
	"github.com/inngest/inngest/pkg/domain"
	"github.com/inngest/inngest/pkg/execution/loops"
	"github.com/inngest/inngest/pkg/execution/state"
	"github.com/oklog/ulid/v2"
)

// ErrLoopRunStateGone means the run is gone, so its inbox snapshot is gone too.
var ErrLoopRunStateGone = errors.New("loop run state is no longer available")

// LoopInboxAuthResolver returns the account ID for the current request.
type LoopInboxAuthResolver func(ctx context.Context) (accountID uuid.UUID, err error)

// StateLoopInboxProviderOptions configures NewStateLoopInboxProvider.
type StateLoopInboxProviderOptions struct {
	State     state.Manager
	LoopInbox loops.InboxStore
	Auth      LoopInboxAuthResolver
}

// NewStateLoopInboxProvider returns a LoopInboxProvider that reads the run's
// metadata to find its tenant, and reads the snapshot and the events from
// loops.InboxStore.
func NewStateLoopInboxProvider(opts StateLoopInboxProviderOptions) LoopInboxProvider {
	return &stateLoopInboxProvider{
		state:     opts.State,
		loopInbox: opts.LoopInbox,
		auth:      opts.Auth,
	}
}

type stateLoopInboxProvider struct {
	state     state.Manager
	loopInbox loops.InboxStore
	auth      LoopInboxAuthResolver
}

func (p *stateLoopInboxProvider) GetLoopInbox(ctx context.Context, runID ulid.ULID, inbox string, reqLimit int) ([]loops.InboxEvent, error) {
	accountID, err := p.auth(ctx)
	if err != nil {
		return nil, err
	}

	// only the metadata is read.  a full load reads every step output of the
	// run, and the SDK calls this on every request.
	md, err := p.state.Metadata(ctx, accountID, runID)
	if errors.Is(err, state.ErrRunNotFound) {
		return nil, fmt.Errorf("%w: %v", ErrLoopRunStateGone, err)
	}
	if err != nil {
		return nil, fmt.Errorf("error loading loop run metadata: %w", err)
	}

	id := md.Identifier
	tenant := domain.NewTenant(id.AccountID, id.WorkspaceID)
	snap, err := p.loopInbox.LoadSnapshot(ctx, tenant, runID)
	if errors.Is(err, loops.ErrSnapshotNotFound) {
		return []loops.InboxEvent{}, nil
	}
	if err != nil {
		return nil, fmt.Errorf("error loading loop inbox snapshot: %w", err)
	}

	ids := snap.Inboxes[inbox]
	if len(ids) == 0 {
		return []loops.InboxEvent{}, nil
	}

	// the saved events are the first ones in the inbox, unless a commit
	// removed some of them.  only the saved ids are returned, so a run never
	// gets an event that arrived after its first request.
	peekLimit := len(ids)
	if reqLimit > 0 && reqLimit < peekLimit {
		peekLimit = reqLimit
	}
	events, err := p.loopInbox.Peek(ctx, loops.Inbox{
		Tenant: tenant,
		LoopID: snap.LoopID,
		Name:   inbox,
	}, peekLimit)
	if err != nil {
		return nil, fmt.Errorf("error reading loop inbox: %w", err)
	}
	saved := make(map[ulid.ULID]struct{}, len(ids))
	for _, evID := range ids {
		saved[evID] = struct{}{}
	}
	out := make([]loops.InboxEvent, 0, len(events))
	for _, ev := range events {
		if _, ok := saved[ev.ID]; !ok {
			continue
		}
		if reqLimit > 0 && len(out) == reqLimit {
			break
		}
		out = append(out, ev)
	}
	return out, nil
}
