package realtime

import (
	"context"
	"encoding/json"
	"time"

	"github.com/inngest/inngest/pkg/logger"
)

const (
	// MaxHold is how long a key's messages are held after the last one, when
	// nothing releases the key first.
	MaxHold = time.Hour
	// MaxHeld is how many messages one key holds.  the oldest go first.
	MaxHeld = 4000
)

// ReleaseHeader is the response header an SDK names held messages in, as a
// JSON list of Released.  the executor drops them once it has saved what the
// response carried.
const ReleaseHeader = "X-Inngest-Realtime-Release"

// Released names held messages by the keys they were held under.
type Released struct {
	Channel string   `json:"channel"`
	Topic   string   `json:"topic"`
	Keys    []string `json:"keys"`
}

// Releaser drops held messages.  whoever keeps what they stood in for calls
// it once that is durable.
type Releaser interface {
	Release(ctx context.Context, t Topic, keys []string)
}

// Replayer returns the messages publishers asked a topic to hold.
type Replayer interface {
	// Held returns the held messages of the topics, in the order each key
	// was given them.  the order of keys is not defined.
	Held(ctx context.Context, topics []Topic) ([]Message, error)
}

func heldKeys(t Topic) string {
	return "{rt:" + t.String() + "}:held"
}

func heldList(t Topic, key string) string {
	return heldKeys(t) + ":" + key
}

func (b *broadcaster) hold(ctx context.Context, t Topic, key, content string) {
	list := heldList(t, key)
	ttl := int64(MaxHold.Seconds())
	for _, res := range b.pubc.DoMulti(
		ctx,
		b.pubc.B().Rpush().Key(list).Element(content).Build(),
		b.pubc.B().Ltrim().Key(list).Start(-MaxHeld).Stop(-1).Build(),
		b.pubc.B().Expire().Key(list).Seconds(ttl).Build(),
		b.pubc.B().Sadd().Key(heldKeys(t)).Member(key).Build(),
		b.pubc.B().Expire().Key(heldKeys(t)).Seconds(ttl).Build(),
	) {
		if err := res.Error(); err != nil {
			logger.StdlibLogger(ctx).Warn("error holding realtime message", "error", err)
			return
		}
	}
}

// Release implements Releaser.
func (b *broadcaster) Release(ctx context.Context, t Topic, keys []string) {
	for _, key := range keys {
		for _, res := range b.pubc.DoMulti(
			ctx,
			b.pubc.B().Del().Key(heldList(t, key)).Build(),
			b.pubc.B().Srem().Key(heldKeys(t)).Member(key).Build(),
		) {
			if err := res.Error(); err != nil {
				logger.StdlibLogger(ctx).Warn("error releasing realtime messages", "error", err)
				return
			}
		}
	}
}

// Held implements Replayer.
func (b *broadcaster) Held(ctx context.Context, topics []Topic) ([]Message, error) {
	out := []Message{}
	for _, t := range topics {
		keys, err := b.pubc.Do(ctx, b.pubc.B().Smembers().Key(heldKeys(t)).Build()).AsStrSlice()
		if err != nil {
			return nil, err
		}
		for _, key := range keys {
			items, err := b.pubc.Do(ctx, b.pubc.B().Lrange().Key(heldList(t, key)).Start(0).Stop(-1).Build()).AsStrSlice()
			if err != nil {
				return nil, err
			}
			// the key's messages expired: forget the key.
			if len(items) == 0 {
				_ = b.pubc.Do(ctx, b.pubc.B().Srem().Key(heldKeys(t)).Member(key).Build()).Error()
				continue
			}
			for _, item := range items {
				var m Message
				if err := json.Unmarshal([]byte(item), &m); err != nil {
					return nil, err
				}
				out = append(out, m)
			}
		}
	}
	return out, nil
}

// replay writes the held messages of the topics to the subscription.  it runs
// after the subscription is live, so a message published meanwhile can reach
// the subscriber twice or ahead of an older one: held messages carry what a
// reader needs to order them.
func replay(ctx context.Context, b Broadcaster, s Subscription, topics []Topic) {
	r, ok := b.(Replayer)
	if !ok {
		return
	}
	held, err := r.Held(ctx, topics)
	if err != nil {
		logger.StdlibLogger(ctx).Warn("error replaying realtime messages", "error", err)
		return
	}
	for _, m := range held {
		m.Replayed = true
		if err := s.WriteMessage(m); err != nil {
			return
		}
	}
}
