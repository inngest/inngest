package event

import (
	"encoding/json"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
)

func TestUnmarshalJSON(t *testing.T) {
	t.Run("sets all fields", func(t *testing.T) {
		r := require.New(t)

		input := `{"id":"evt-1","name":"test/event","data":{"key":"val"},"ts":1700000000000,"v":"2024-01-01","meta":{"sessions":{"conversation_id":"conversation_1234","priority":1}},"user":{"email":"a@b.com"}}`

		var evt Event
		err := json.Unmarshal([]byte(input), &evt)
		r.NoError(err)

		r.Equal("evt-1", evt.ID)
		r.Equal("test/event", evt.Name)
		r.Equal(map[string]any{"key": "val"}, evt.Data)
		r.Equal(int64(1700000000000), evt.Timestamp)
		r.Equal("2024-01-01", evt.Version)
		r.Equal(Sessions{"conversation_id": "conversation_1234", "priority": "1"}, evt.Meta.Sessions)
		r.Equal(map[string]any{"email": "a@b.com"}, evt.User)
	})

	t.Run("ignores top-level sessions", func(t *testing.T) {
		r := require.New(t)

		var evt Event
		err := json.Unmarshal([]byte(`{"name":"test/event","data":{},"sessions":{"conversation_id":"conversation_1234"}}`), &evt)
		r.NoError(err)

		r.Empty(evt.Meta.Sessions)
	})

	t.Run("sets size to byte length of input", func(t *testing.T) {
		r := require.New(t)

		input := `{"name":"test/event","data":{}}`

		var evt Event
		err := json.Unmarshal([]byte(input), &evt)
		r.NoError(err)

		r.Equal(len(input), evt.Size())
	})

	t.Run("invalid JSON returns error", func(t *testing.T) {
		r := require.New(t)

		var evt Event
		err := json.Unmarshal([]byte(`{invalid`), &evt)
		r.Error(err)
	})

	t.Run("null manual session value is a tombstone, not an error", func(t *testing.T) {
		r := require.New(t)

		var evt Event
		err := json.Unmarshal([]byte(`{"name":"test/event","data":{},"meta":{"sessions":{"conversation_id":null}}}`), &evt)
		r.NoError(err)
		// The tombstone is captured off the wire, not surfaced as a session id.
		r.Empty(evt.Meta.Sessions)
	})

	t.Run("boolean session value returns error", func(t *testing.T) {
		r := require.New(t)

		var evt Event
		err := json.Unmarshal([]byte(`{"name":"test/event","data":{},"meta":{"sessions":{"active":true}}}`), &evt)
		r.EqualError(err, `event session "active" must be a string, number, or null`)
	})

	t.Run("preserves numeric session precision", func(t *testing.T) {
		r := require.New(t)

		var evt Event
		err := json.Unmarshal([]byte(`{"name":"test/event","data":{},"meta":{"sessions":{"conversation_id":9007199254740993}}}`), &evt)
		r.NoError(err)

		r.Equal(Sessions{"conversation_id": "9007199254740993"}, evt.Meta.Sessions)
	})

	t.Run("omits empty meta when marshalled", func(t *testing.T) {
		r := require.New(t)

		byt, err := json.Marshal(Event{Name: "test/event", Data: map[string]any{}})
		r.NoError(err)

		r.NotContains(string(byt), `"meta"`)
	})

	t.Run("Size falls back to marshal when not unmarshalled", func(t *testing.T) {
		r := require.New(t)

		evt := Event{
			Name: "test/event",
			Data: map[string]any{"key": "val"},
		}

		byt, err := json.Marshal(evt)
		r.NoError(err)
		r.Equal(len(byt), evt.Size())
	})
}

func TestEventValidateName(t *testing.T) {
	tests := []struct {
		name      string
		eventName string
		wantErr   string
	}{
		{
			name:      "valid",
			eventName: "app/user.created",
		},
		{
			name:    "empty",
			wantErr: "event name is empty",
		},
		{
			name:      "embedded NUL",
			eventName: "app/user\x00.created",
			wantErr:   "event name contains a NUL character",
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			err := (Event{Name: tt.eventName}).Validate(t.Context())
			if tt.wantErr == "" {
				require.NoError(t, err)
				return
			}
			require.EqualError(t, err, tt.wantErr)
		})
	}
}

func TestEventValidateSessions(t *testing.T) {
	t.Run("allows valid sessions", func(t *testing.T) {
		evt := Event{
			Name: "test/event",
			Meta: EventMeta{
				Sessions: Sessions{"conversation_id": "conversation_1234"},
			},
		}

		require.NoError(t, evt.Validate(t.Context()))
	})

	t.Run("rejects too many sessions", func(t *testing.T) {
		evt := Event{
			Name: "test/event",
			Meta: EventMeta{
				Sessions: Sessions{
					"a": "1",
					"b": "2",
					"c": "3",
					"d": "4",
					"e": "5",
					"f": "6",
				},
			},
		}

		require.EqualError(t, evt.Validate(t.Context()), "event sessions can include at most 5 entries")
	})

	t.Run("rejects empty session key", func(t *testing.T) {
		evt := Event{
			Name: "test/event",
			Meta: EventMeta{
				Sessions: Sessions{"": "conversation_1234"},
			},
		}

		require.EqualError(t, evt.Validate(t.Context()), "event session keys cannot be empty")
	})
}

func TestEventValidateTimestamp(t *testing.T) {
	now := time.Date(2026, 12, 3, 9, 0, 0, 0, time.UTC)

	t.Run("rejects overflowing large timestamp after 2100", func(t *testing.T) {
		evt, err := NewEvent([]byte(`{"name":"0","ts":3616724959280246832}`))
		require.NoError(t, err)

		_, err = NormalizeInbound(t.Context(), evt, now)
		require.EqualError(t, err, "timestamp is after Jan 1, 2100")
	})

	t.Run("rejects large negative timestamp before 1980", func(t *testing.T) {
		evt := Event{
			Name:      "test/event",
			Timestamp: -3616724959280246832,
		}
		err := evt.Validate(t.Context())
		require.EqualError(t, err, "timestamp is before Jan 1, 1980")
	})

	t.Run("accepts timestamp within bounds", func(t *testing.T) {
		evt := Event{
			Name:      "test/event",
			Timestamp: now.UnixMilli(),
		}
		require.NoError(t, evt.Validate(t.Context()))
	})
}
