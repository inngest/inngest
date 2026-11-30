package sdkrequest

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/url"
	"slices"
	"strings"
	"sync"
	"time"

	"github.com/inngest/inngestgo/internal/opcode"
	"github.com/inngest/inngestgo/internal/signingkey"
	"github.com/inngest/inngestgo/pkg/env"
	str2duration "github.com/xhit/go-str2duration/v2"
)

// LoopCollector gathers the wake, end, subscribe, unsubscribe, and inbox
// read calls a loop handler makes during one run.  none of the calls hijack
// control.
// the SDK sends the result in the LoopReturn opcode when the loop handler
// returns nil and no step hijacked the run.
type LoopCollector struct {
	mu          sync.Mutex
	wake        *opcode.LoopWake
	end         bool
	subscribe   map[string]opcode.LoopSubscribe
	unsubscribe map[string]struct{}
	// inboxes contains the events fetched from the API for each inbox,
	// so each inbox is fetched at most once per request.
	inboxes    map[string]*loopInbox
	read       map[string][]string
	httpClient *http.Client
}

// loopInbox is the events of one inbox and the index of the next unread
// event.
type loopInbox struct {
	events []LoopInboxEvent
	next   int
}

// LoopInboxEvent is one event in a loop inbox.  ID is the inbox id the
// SDK sends back in LoopReturn.Read.  it is not the event id.
type LoopInboxEvent struct {
	ID    string          `json:"id"`
	Event json.RawMessage `json:"event"`
}

func newLoopCollector(httpClient *http.Client) *LoopCollector {
	if httpClient == nil {
		httpClient = http.DefaultClient
	}
	return &LoopCollector{
		subscribe:   map[string]opcode.LoopSubscribe{},
		unsubscribe: map[string]struct{}{},
		inboxes:     map[string]*loopInbox{},
		read:        map[string][]string{},
		httpClient:  httpClient,
	}
}

// Wake schedules the next run.  the last call in a run wins.
func (c *LoopCollector) Wake(id string, after time.Duration) {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.wake = &opcode.LoopWake{
		ID:    id,
		After: str2duration.String(after),
	}
}

// End finishes the instance.  it drops any wake from the result.
func (c *LoopCollector) End() {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.end = true
}

// Subscribe records a subscription to event, filtered by expr.  a repeated
// id in one run keeps the last call.  it also drops an Unsubscribe for the
// same id made earlier in this run.  a zero ttl sends no ttl.  loop.Subscribe
// rejects a negative ttl before this call.
func (c *LoopCollector) Subscribe(id string, event, expr string, ttl time.Duration) {
	c.mu.Lock()
	defer c.mu.Unlock()
	delete(c.unsubscribe, id)
	sub := opcode.LoopSubscribe{
		ID:    id,
		Event: event,
		If:    expr,
	}
	if ttl > 0 {
		sub.TTL = str2duration.String(ttl)
	}
	c.subscribe[id] = sub
}

// Unsubscribe removes a subscription.  it also drops a Subscribe for the
// same id made earlier in this run.
func (c *LoopCollector) Unsubscribe(id string) {
	c.mu.Lock()
	defer c.mu.Unlock()
	delete(c.subscribe, id)
	c.unsubscribe[id] = struct{}{}
}

// Result builds the LoopReturn payload for the given state.  version is
// the version from the request's loop block and is sent back unchanged.
// subscribe entries and unsubscribe ids are sorted by id so the payload
// is stable.
func (c *LoopCollector) Result(state json.RawMessage, version int64) opcode.LoopReturn {
	c.mu.Lock()
	defer c.mu.Unlock()

	ret := opcode.LoopReturn{
		State:   state,
		Version: version,
		End:     c.end,
	}
	if !c.end && c.wake != nil {
		wake := *c.wake
		ret.Wake = &wake
	}
	for _, sub := range c.subscribe {
		ret.Subscribe = append(ret.Subscribe, sub)
	}
	slices.SortFunc(ret.Subscribe, func(a, b opcode.LoopSubscribe) int {
		return strings.Compare(a.ID, b.ID)
	})
	for id := range c.unsubscribe {
		ret.Unsubscribe = append(ret.Unsubscribe, id)
	}
	slices.Sort(ret.Unsubscribe)
	for id, ids := range c.read {
		if ret.Read == nil {
			ret.Read = map[string][]string{}
		}
		ret.Read[id] = slices.Clone(ids)
	}
	return ret
}

// ReadLoopInbox calls decode for up to n unread events from the inbox id,
// or for all unread events when n is below zero.  it records each event it
// gives to decode as read.  it stops at the first event that decode rejects
// and returns the error.  that event is also recorded as read, so the server
// deletes it and it does not block later reads.  the first read of an inbox
// in a request fetches its events from the API.  it never waits for new
// events.
func ReadLoopInbox(ctx context.Context, mgr InvocationManager, id string, n int, decode func(json.RawMessage) error) error {
	req := mgr.Request()
	if req == nil || req.Loop == nil || req.Loop.Inboxes[id].Count <= 0 {
		return nil
	}

	c := mgr.Loop()
	c.mu.Lock()
	defer c.mu.Unlock()

	inbox, ok := c.inboxes[id]
	if !ok {
		events, err := fetchLoopInbox(ctx, mgr, c.httpClient, req.CallCtx.RunID, id)
		if err != nil {
			return err
		}
		inbox = &loopInbox{events: events}
		c.inboxes[id] = inbox
	}

	unread := inbox.events[inbox.next:]
	if n >= 0 && n < len(unread) {
		unread = unread[:n]
	}
	for _, ev := range unread {
		inbox.next++
		c.read[id] = append(c.read[id], ev.ID)
		if err := decode(ev.Event); err != nil {
			return fmt.Errorf("error decoding event %s in inbox %q: %w", ev.ID, id, err)
		}
	}
	return nil
}

// fetchLoopInbox loads the events the server saved for this run's inbox.
func fetchLoopInbox(ctx context.Context, mgr InvocationManager, client *http.Client, runID, id string) ([]LoopInboxEvent, error) {
	base := mgr.APIBaseURL()
	if base == "" {
		base = env.APIServerURL(nil)
	}
	key, err := hashSigningKey(mgr.SigningKey())
	if err != nil {
		return nil, fmt.Errorf("invalid signing key: %w", err)
	}
	fallback, err := hashSigningKey(mgr.SigningKeyFallback())
	if err != nil {
		return nil, fmt.Errorf("invalid fallback signing key: %w", err)
	}

	opts := LoadFromAPIOpts{
		APIBaseURL:        base,
		AuthToken:         key,
		AuthTokenFallback: fallback,
	}
	path := fmt.Sprintf("/v2/execution/runs/%s/loop/inboxes/%s", url.PathEscape(runID), url.PathEscape(id))
	var resp struct {
		Data []LoopInboxEvent `json:"data"`
	}
	if err := fetchAPIData(ctx, client, opts, path, &resp); err != nil {
		return nil, fmt.Errorf("failed to read loop inbox %q: %w", id, err)
	}
	return resp.Data, nil
}

func hashSigningKey(key string) (string, error) {
	if key == "" {
		return "", nil
	}
	hashed, err := signingkey.Hash([]byte(key))
	return string(hashed), err
}
