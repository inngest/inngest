package sdkobject

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"

	"github.com/inngest/inngest/pkg/execution/driver"
	"github.com/inngest/inngestgo"
	"github.com/inngest/inngestgo/object"
	"github.com/oklog/ulid/v2"
	"github.com/stretchr/testify/require"
)

type orderData struct {
	Order int `json:"order"`
}

// inboxAPI is a fake v2 API that serves the same inbox events for every
// request.  it records the path and the X-Inbox-Client header of each
// request.
type inboxAPI struct {
	srv     *httptest.Server
	ids     []ulid.ULID
	mu      sync.Mutex
	paths   []string
	clients []string
	status  int
}

// newInboxAPI serves one event per order.  an order that is not an int does
// not decode into orderData.
func newInboxAPI(t *testing.T, orders ...any) *inboxAPI {
	t.Helper()

	api := &inboxAPI{
		status: http.StatusOK,
	}
	type item struct {
		ID    string         `json:"id"`
		Event map[string]any `json:"event"`
	}
	var data []item
	for _, order := range orders {
		id := ulid.Make()
		api.ids = append(api.ids, id)
		data = append(data, item{
			ID: id.String(),
			Event: map[string]any{
				"name": "test/order",
				"data": map[string]any{
					"order": order,
				},
			},
		})
	}
	api.srv = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		api.mu.Lock()
		api.paths = append(api.paths, r.URL.Path)
		api.clients = append(api.clients, r.Header.Get("X-Inbox-Client"))
		status := api.status
		api.mu.Unlock()
		w.WriteHeader(status)
		_ = json.NewEncoder(w).Encode(map[string]any{
			"data": data,
		})
	}))
	t.Cleanup(api.srv.Close)
	return api
}

func (a *inboxAPI) requests() []string {
	a.mu.Lock()
	defer a.mu.Unlock()
	return append([]string{}, a.paths...)
}

// headerTransport sets the X-Inbox-Client header on each request.
type headerTransport struct{}

func (headerTransport) RoundTrip(r *http.Request) (*http.Response, error) {
	r = r.Clone(r.Context())
	r.Header.Set("X-Inbox-Client", "custom")
	return http.DefaultTransport.RoundTrip(r)
}

// newInboxObject builds an object whose client reads inboxes from apiURL.  a nil
// httpClient uses the default client.
func newInboxObject(t *testing.T, apiURL string, httpClient *http.Client, f inngestgo.ObjectFunction[counter, tickData]) inngestgo.Client {
	t.Helper()

	c, err := inngestgo.NewClient(inngestgo.ClientOpts{
		AppID:      "objects",
		Dev:        new(true),
		APIBaseURL: new(apiURL),
		HTTPClient: httpClient,
	})
	require.NoError(t, err)

	_, err = inngestgo.CreateObject(
		c,
		inngestgo.ObjectOpts[counter]{
			FunctionOpts: inngestgo.FunctionOpts{
				ID: "inbox",
			},
			Key: "event.data.id",
		},
		inngestgo.EventTrigger("object/tick", nil),
		f,
	)
	require.NoError(t, err)
	return c
}

// inboxObject is the object block for a subscription run with count events in
// the orders inbox.
func inboxObject(count int) *driver.SDKObjectRequest {
	l := eventObject()
	l.Input = driver.SDKObjectInput{
		Kind: "subscription",
		ID:   "orders",
	}
	l.Inboxes = map[string]driver.SDKObjectInbox{
		"orders": {
			Count: count,
		},
	}
	return l
}

func subscribeOrders(ctx context.Context) (*object.Inbox[orderData], error) {
	return object.Subscribe[orderData](ctx, "orders", object.SubscribeOpts{
		Event: "test/order",
	})
}

func TestObjectInbox(t *testing.T) {
	t.Run("reads in order and records read ids", func(t *testing.T) {
		api := newInboxAPI(t, 1, 2, 3, 4)
		var got []int
		var empty *inngestgo.GenericEvent[orderData]
		c := newInboxObject(t, api.srv.URL, nil, func(ctx context.Context, in inngestgo.ObjectInput[tickData], state *counter) error {
			inbox, err := subscribeOrders(ctx)
			if err != nil {
				return err
			}
			next, err := inbox.Next(ctx)
			if err != nil {
				return err
			}
			got = append(got, next.Data.Order)

			two, err := inbox.Batch(ctx, 2)
			if err != nil {
				return err
			}
			rest, err := inbox.Batch(ctx)
			if err != nil {
				return err
			}
			for _, ev := range append(two, rest...) {
				got = append(got, ev.Data.Order)
			}

			empty, err = inbox.Next(ctx)
			return err
		})

		ret := objectReturn(t, post(t, c, "inbox", objectRequest(t, "a", inboxObject(4))))
		require.Equal(t, []int{1, 2, 3, 4}, got)
		require.Nil(t, empty)
		require.Equal(t, map[string][]ulid.ULID{
			"orders": api.ids,
		}, ret.Read)

		// the subscription is sent on every call.
		require.Len(t, ret.Subscribe, 1)
		require.Equal(t, "orders", ret.Subscribe[0].ID)

		// the inbox is fetched once for the request.
		paths := api.requests()
		require.Len(t, paths, 1)
		require.True(t, strings.HasPrefix(paths[0], "/v2/execution/runs/"), paths[0])
		require.True(t, strings.HasSuffix(paths[0], "/object/inboxes/orders"), paths[0])
	})

	t.Run("a batch limit leaves the rest unread", func(t *testing.T) {
		api := newInboxAPI(t, 1, 2, 3)
		c := newInboxObject(t, api.srv.URL, nil, func(ctx context.Context, in inngestgo.ObjectInput[tickData], state *counter) error {
			inbox, err := subscribeOrders(ctx)
			if err != nil {
				return err
			}
			_, err = inbox.Batch(ctx, 2)
			return err
		})

		ret := objectReturn(t, post(t, c, "inbox", objectRequest(t, "a", inboxObject(3))))
		require.Equal(t, map[string][]ulid.ULID{
			"orders": api.ids[:2],
		}, ret.Read)
	})

	t.Run("no events skips the API", func(t *testing.T) {
		api := newInboxAPI(t, 1)
		var next *inngestgo.GenericEvent[orderData]
		c := newInboxObject(t, api.srv.URL, nil, func(ctx context.Context, in inngestgo.ObjectInput[tickData], state *counter) error {
			inbox, err := subscribeOrders(ctx)
			if err != nil {
				return err
			}
			next, err = inbox.Next(ctx)
			return err
		})

		ret := objectReturn(t, post(t, c, "inbox", objectRequest(t, "a", eventObject())))
		require.Nil(t, next)
		require.Empty(t, ret.Read)
		require.Empty(t, api.requests())
	})

	t.Run("end sends an unsubscribe", func(t *testing.T) {
		api := newInboxAPI(t, 1)
		c := newInboxObject(t, api.srv.URL, nil, func(ctx context.Context, in inngestgo.ObjectInput[tickData], state *counter) error {
			inbox, err := subscribeOrders(ctx)
			if err != nil {
				return err
			}
			if _, err := inbox.Next(ctx); err != nil {
				return err
			}
			return inbox.End(ctx)
		})

		ret := objectReturn(t, post(t, c, "inbox", objectRequest(t, "a", inboxObject(1))))
		require.Empty(t, ret.Subscribe)
		require.Equal(t, []string{"orders"}, ret.Unsubscribe)
		require.Equal(t, map[string][]ulid.ULID{
			"orders": api.ids,
		}, ret.Read)
	})

	t.Run("a bad event is read and the rest stay unread", func(t *testing.T) {
		api := newInboxAPI(t, 1, "bad", 3)
		var (
			first    []inngestgo.GenericEvent[orderData]
			firstErr error
			second   []inngestgo.GenericEvent[orderData]
		)
		c := newInboxObject(t, api.srv.URL, nil, func(ctx context.Context, in inngestgo.ObjectInput[tickData], state *counter) error {
			inbox, err := subscribeOrders(ctx)
			if err != nil {
				return err
			}
			first, firstErr = inbox.Batch(ctx)
			second, err = inbox.Batch(ctx)
			return err
		})

		ret := objectReturn(t, post(t, c, "inbox", objectRequest(t, "a", inboxObject(3))))
		require.Len(t, first, 1)
		require.Equal(t, 1, first[0].Data.Order)
		require.ErrorContains(t, firstErr, "error decoding event "+api.ids[1].String())
		require.Len(t, second, 1)
		require.Equal(t, 3, second[0].Data.Order)
		require.Equal(t, map[string][]ulid.ULID{
			"orders": api.ids,
		}, ret.Read)
	})

	t.Run("the client's http client fetches the inbox", func(t *testing.T) {
		api := newInboxAPI(t, 1)
		httpClient := &http.Client{
			Transport: headerTransport{},
		}
		c := newInboxObject(t, api.srv.URL, httpClient, func(ctx context.Context, in inngestgo.ObjectInput[tickData], state *counter) error {
			inbox, err := subscribeOrders(ctx)
			if err != nil {
				return err
			}
			_, err = inbox.Next(ctx)
			return err
		})

		objectReturn(t, post(t, c, "inbox", objectRequest(t, "a", inboxObject(1))))
		api.mu.Lock()
		defer api.mu.Unlock()
		require.Equal(t, []string{"custom"}, api.clients)
	})

	t.Run("an API error retries the run", func(t *testing.T) {
		api := newInboxAPI(t, 1)
		api.mu.Lock()
		api.status = http.StatusInternalServerError
		api.mu.Unlock()
		c := newInboxObject(t, api.srv.URL, nil, func(ctx context.Context, in inngestgo.ObjectInput[tickData], state *counter) error {
			inbox, err := subscribeOrders(ctx)
			if err != nil {
				return err
			}
			_, err = inbox.Next(ctx)
			return err
		})

		rec := post(t, c, "inbox", objectRequest(t, "a", inboxObject(1)))
		require.Equal(t, http.StatusInternalServerError, rec.Code, rec.Body.String())
		require.Empty(t, rec.Header().Get("X-Inngest-No-Retry"))
		require.Contains(t, rec.Body.String(), `failed to read object inbox`)
	})
}
