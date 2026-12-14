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

// ObjectCollector gathers the wake, end, subscribe, unsubscribe, and inbox
// read calls an object handler makes during one run.  none of the calls hijack
// control.
// the SDK sends the result in the ObjectReturn opcode when the object handler
// returns nil and no step hijacked the run.
type ObjectCollector struct {
	mu          sync.Mutex
	wake        *opcode.ObjectWake
	end         bool
	subscribe   map[string]opcode.ObjectSubscribe
	unsubscribe map[string]struct{}
	// inboxes contains the events fetched from the API for each inbox,
	// so each inbox is fetched at most once per request.
	inboxes    map[string]*objectInbox
	read       map[string][]string
	httpClient *http.Client
}

// objectInbox is the events of one inbox and the index of the next unread
// event.
type objectInbox struct {
	events []ObjectInboxEvent
	next   int
}

// ObjectInboxEvent is one event in an object inbox.  ID is the inbox id the
// SDK sends back in ObjectReturn.Read.  it is not the event id.
type ObjectInboxEvent struct {
	ID    string          `json:"id"`
	Event json.RawMessage `json:"event"`
}

func newObjectCollector(httpClient *http.Client) *ObjectCollector {
	if httpClient == nil {
		httpClient = http.DefaultClient
	}
	return &ObjectCollector{
		subscribe:   map[string]opcode.ObjectSubscribe{},
		unsubscribe: map[string]struct{}{},
		inboxes:     map[string]*objectInbox{},
		read:        map[string][]string{},
		httpClient:  httpClient,
	}
}

// Wake schedules the next run.  the last call in a run wins.
func (c *ObjectCollector) Wake(id string, after time.Duration) {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.wake = &opcode.ObjectWake{
		ID:    id,
		After: str2duration.String(after),
	}
}

// End finishes the instance.  it drops any wake from the result.
func (c *ObjectCollector) End() {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.end = true
}

// Subscribe records a subscription to event, filtered by expr.  a repeated
// id in one run keeps the last call.  it also drops an Unsubscribe for the
// same id made earlier in this run.  a zero ttl sends no ttl.  object.Subscribe
// rejects a negative ttl before this call.
func (c *ObjectCollector) Subscribe(id string, event, expr string, ttl time.Duration) {
	c.mu.Lock()
	defer c.mu.Unlock()
	delete(c.unsubscribe, id)
	sub := opcode.ObjectSubscribe{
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
func (c *ObjectCollector) Unsubscribe(id string) {
	c.mu.Lock()
	defer c.mu.Unlock()
	delete(c.subscribe, id)
	c.unsubscribe[id] = struct{}{}
}

// Result builds the ObjectReturn payload for the given state.  version is
// the version from the request's object block and is sent back unchanged.
// subscribe entries and unsubscribe ids are sorted by id so the payload
// is stable.
func (c *ObjectCollector) Result(state json.RawMessage, version int64) opcode.ObjectReturn {
	c.mu.Lock()
	defer c.mu.Unlock()

	ret := opcode.ObjectReturn{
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
	slices.SortFunc(ret.Subscribe, func(a, b opcode.ObjectSubscribe) int {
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

// ReadObjectInbox calls decode for up to n unread events from the inbox id,
// or for all unread events when n is below zero.  it records each event it
// gives to decode as read.  it stops at the first event that decode rejects
// and returns the error.  that event is also recorded as read, so the server
// deletes it and it does not block later reads.  the first read of an inbox
// in a request fetches its events from the API.  it never waits for new
// events.
func ReadObjectInbox(ctx context.Context, mgr InvocationManager, id string, n int, decode func(json.RawMessage) error) error {
	req := mgr.Request()
	if req == nil || req.Object == nil || req.Object.Inboxes[id].Count <= 0 {
		return nil
	}

	c := mgr.Object()
	c.mu.Lock()
	defer c.mu.Unlock()

	inbox, ok := c.inboxes[id]
	if !ok {
		events, err := fetchObjectInbox(ctx, mgr, c.httpClient, req.CallCtx.RunID, id)
		if err != nil {
			return err
		}
		inbox = &objectInbox{events: events}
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

// fetchObjectInbox loads the events the server saved for this run's inbox.
func fetchObjectInbox(ctx context.Context, mgr InvocationManager, client *http.Client, runID, id string) ([]ObjectInboxEvent, error) {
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
	path := fmt.Sprintf("/v2/execution/runs/%s/object/inboxes/%s", url.PathEscape(runID), url.PathEscape(id))
	var resp struct {
		Data []ObjectInboxEvent `json:"data"`
	}
	if err := fetchAPIData(ctx, client, opts, path, &resp); err != nil {
		return nil, fmt.Errorf("failed to read object inbox %q: %w", id, err)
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
