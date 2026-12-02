package realtime

import (
	"context"
	"encoding/json"
	"time"

	"github.com/inngest/inngest/pkg/logger"
)

const (
	// MaxHold is the longest a key's messages are held after the last one,
	// and how long they are held when the publisher does not say.
	MaxHold = time.Hour
	// MaxHeld is how many messages one key holds.  the oldest go first.
	MaxHeld = 4000
)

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

// hold keeps content under the key and sets how long the key's messages
// live from now, so a publisher's last message can shorten what it held.
func (b *broadcaster) hold(ctx context.Context, t Topic, key, content string, d time.Duration) {
	if d <= 0 || d > MaxHold {
		d = MaxHold
	}
	list := heldList(t, key)
	for _, res := range b.pubc.DoMulti(
		ctx,
		b.pubc.B().Rpush().Key(list).Element(content).Build(),
		b.pubc.B().Ltrim().Key(list).Start(-MaxHeld).Stop(-1).Build(),
		b.pubc.B().Expire().Key(list).Seconds(int64(d.Seconds())).Build(),
		b.pubc.B().Sadd().Key(heldKeys(t)).Member(key).Build(),
		b.pubc.B().Expire().Key(heldKeys(t)).Seconds(int64(MaxHold.Seconds())).Build(),
	) {
		if err := res.Error(); err != nil {
			logger.StdlibLogger(ctx).Warn("error holding realtime message", "error", err)
			return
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
		if err := s.WriteMessage(m); err != nil {
			return
		}
	}
}
