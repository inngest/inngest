package realtime

import (
	"context"
	"io"
	"net"
	"sync/atomic"
	"testing"
	"time"

	"github.com/alicebob/miniredis/v2"
	"github.com/google/uuid"
	"github.com/inngest/inngest/pkg/execution/realtime/streamingtypes"
	"github.com/redis/rueidis"
	"github.com/stretchr/testify/require"
)

// When Redis replies slower than runTopic's 1s UNSUBSCRIBE timeout, the old
// worker closes done before its `unsubscribe` push is read. The successor
// then sends SUBSCRIBE on the same pipe, and the late push closes the new
// listener, failing the resubscribe with "ended before confirmation".
func TestResubscribeAfterSlowUnsubscribe(t *testing.T) {
	r := miniredis.RunT(t)
	var lag atomic.Int64 // server->client delay, ns
	addr := laggyProxy(t, r.Addr(), &lag)

	newClient := func(a string) rueidis.Client {
		c, err := rueidis.NewClient(rueidis.ClientOption{InitAddress: []string{a}, DisableCache: true, ForceSingleClient: true})
		require.NoError(t, err)
		t.Cleanup(c.Close)
		return c
	}
	b := NewRedisBroadcaster(newClient(r.Addr()), newClient(addr))

	topic := streamingtypes.Topic{
		Kind: streamingtypes.TopicKindRun, EnvID: uuid.New(),
		Channel: uuid.NewString(), Name: "$run",
	}
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()

	s1 := NewInmemorySubscription(uuid.New(), func([]byte) error { return nil })
	require.NoError(t, b.Subscribe(ctx, s1, []Topic{topic}))

	// Redis becomes slow: replies arrive 1.5s late (> the 1s UNSUBSCRIBE timeout).
	lag.Store(int64(1500 * time.Millisecond))

	// Last subscriber leaves (refCount 0), and a client resubscribes at once.
	require.NoError(t, b.Unsubscribe(ctx, s1.ID(), []Topic{topic}))
	s2 := NewInmemorySubscription(uuid.New(), func([]byte) error { return nil })
	// Topic workers and keepalives outlive ctx: stop them and wait before the
	// Redis clients close (registered later, so this cleanup runs first).
	t.Cleanup(func() {
		lag.Store(0)
		bc := b.(*broadcaster)
		_ = bc.CloseSubscription(context.Background(), s1.ID())
		_ = bc.CloseSubscription(context.Background(), s2.ID())
		bc.l.Lock()
		for _, w := range bc.topicWorkers {
			w.cancel()
		}
		bc.l.Unlock()
		stopped := make(chan struct{})
		go func() { bc.wg.Wait(); close(stopped) }()
		select {
		case <-stopped:
		case <-time.After(10 * time.Second):
			t.Error("broadcaster goroutines still running after cleanup")
		}
	})
	err := b.Subscribe(ctx, s2, []Topic{topic})
	require.NoError(t, err, "resubscribe after a slow UNSUBSCRIBE should confirm")
}

// laggyProxy forwards TCP to target, delivering server->client bytes `lag`
// after they were read (order preserved).
func laggyProxy(t *testing.T, target string, lag *atomic.Int64) string {
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	require.NoError(t, err)
	t.Cleanup(func() { _ = ln.Close() })
	go func() {
		for {
			c, err := ln.Accept()
			if err != nil {
				return
			}
			s, err := net.Dial("tcp", target)
			if err != nil {
				_ = c.Close()
				continue
			}
			go func() { _, _ = io.Copy(s, c); _ = s.Close() }()
			type chunk struct {
				at   time.Time
				data []byte
			}
			ch := make(chan chunk, 1024)
			go func() {
				defer close(ch)
				buf := make([]byte, 32<<10)
				for {
					n, err := s.Read(buf)
					if n > 0 {
						ch <- chunk{time.Now().Add(time.Duration(lag.Load())), append([]byte(nil), buf[:n]...)}
					}
					if err != nil {
						return
					}
				}
			}()
			go func() {
				defer c.Close()
				for ck := range ch {
					time.Sleep(time.Until(ck.at))
					if _, err := c.Write(ck.data); err != nil {
						return
					}
				}
			}()
		}
	}()
	return ln.Addr().String()
}
