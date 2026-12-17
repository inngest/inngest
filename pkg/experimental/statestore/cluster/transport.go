package cluster

import (
	"context"
	"fmt"
	"sync"
	"time"

	"github.com/inngest/inngest/pkg/experimental/statestore/sys"
)

// Handler processes one inbound wire RPC frame and returns the response message
// ID and binary payload.
type Handler func(ctx context.Context, msgID uint8, payload []byte) (uint8, []byte, error)

// RPCTransport sends framed request-response RPCs between storage nodes.
// Call is used for latency-sensitive control and small replication frames,
// while CallBulk isolates large (>256 KiB) writes and catchup chunk transfers.
type RPCTransport interface {
	Call(ctx context.Context, addr string, msgID uint8, payload []byte) (respMsgID uint8, respPayload []byte, err error)
	CallBulk(ctx context.Context, addr string, msgID uint8, payload []byte) (respMsgID uint8, respPayload []byte, err error)
}

// KeyedTransport is an optional interface implemented by transports (such as
// tcp.Transport) that support deterministic stream affinity by routing key
// (e.g. ShardID) so pipelined RPCs for the same shard share a single TCP stream
// without head-of-line blocking unrelated shards.
type KeyedTransport interface {
	CallKeyed(ctx context.Context, addr string, key uint64, msgID uint8, payload []byte) (respMsgID uint8, respPayload []byte, err error)
	CallBulkKeyed(ctx context.Context, addr string, key uint64, msgID uint8, payload []byte) (respMsgID uint8, respPayload []byte, err error)
}

type orderedKeyedTransport interface {
	CallKeyedOrdered(ctx context.Context, addr string, key uint64, msgID uint8, payload []byte, onEnqueued func()) (respMsgID uint8, respPayload []byte, err error)
	CallBulkKeyedOrdered(ctx context.Context, addr string, key uint64, msgID uint8, payload []byte, onEnqueued func()) (respMsgID uint8, respPayload []byte, err error)
}

type pooledBulkRPCTransport interface {
	CallBulkPooled(ctx context.Context, addr string, msgID uint8, payload []byte) (respMsgID uint8, respPayload []byte, release func(), err error)
}

func noopBulkRelease() {}

func callBulkPooled(ctx context.Context, tr RPCTransport, addr string, msgID uint8, payload []byte) (uint8, []byte, func(), error) {
	if p, ok := tr.(pooledBulkRPCTransport); ok {
		return p.CallBulkPooled(ctx, addr, msgID, payload)
	}
	respID, respPayload, err := tr.CallBulk(ctx, addr, msgID, payload)
	return respID, respPayload, noopBulkRelease, err
}

// DropHook allows tests and simulations to inspect, reject, or inject errors on
// individual in-flight RPCs in MemTransport.
type DropHook func(from, to string, msgID uint8, payload []byte, bulk bool) error

type linkKey struct {
	from string
	to   string
}

// MemTransport is a deterministic in-process RPCTransport driven by an injected
// sys.Clock. It supports per-link partitions, asymmetric latency injection for
// small and bulk channels, and custom drop hooks for deterministic testing.
type MemTransport struct {
	clock sys.Clock

	mu          sync.RWMutex
	handlers    map[string]Handler
	isolated    map[string]bool
	partitioned map[linkKey]bool
	latency     map[linkKey]time.Duration
	bulkLatency map[linkKey]time.Duration
	dropHook    DropHook
}

// NewMemTransport constructs an in-process RPCTransport backed by clock.
func NewMemTransport(clock sys.Clock) *MemTransport {
	if clock == nil {
		clock = sys.NewRealClock()
	}
	return &MemTransport{
		clock:       clock,
		handlers:    make(map[string]Handler),
		isolated:    make(map[string]bool),
		partitioned: make(map[linkKey]bool),
		latency:     make(map[linkKey]time.Duration),
		bulkLatency: make(map[linkKey]time.Duration),
	}
}

// Register binds handler to addr.
func (t *MemTransport) Register(addr string, handler Handler) {
	t.mu.Lock()
	defer t.mu.Unlock()
	t.handlers[addr] = handler
}

// Unregister removes any handler registered at addr.
func (t *MemTransport) Unregister(addr string) {
	t.mu.Lock()
	defer t.mu.Unlock()
	delete(t.handlers, addr)
}

// Partition blocks traffic in both directions between a and b.
func (t *MemTransport) Partition(a, b string) {
	t.mu.Lock()
	defer t.mu.Unlock()
	t.partitioned[linkKey{from: a, to: b}] = true
	t.partitioned[linkKey{from: b, to: a}] = true
}

// PartitionOneWay blocks traffic from fromAddr to toAddr.
func (t *MemTransport) PartitionOneWay(fromAddr, toAddr string) {
	t.mu.Lock()
	defer t.mu.Unlock()
	t.partitioned[linkKey{from: fromAddr, to: toAddr}] = true
}

// Heal restores connectivity in both directions between a and b.
func (t *MemTransport) Heal(a, b string) {
	t.mu.Lock()
	defer t.mu.Unlock()
	delete(t.partitioned, linkKey{from: a, to: b})
	delete(t.partitioned, linkKey{from: b, to: a})
}

// Isolate disconnects addr from all peers.
func (t *MemTransport) Isolate(addr string) {
	t.mu.Lock()
	defer t.mu.Unlock()
	t.isolated[addr] = true
}

// Unisolate reconnects addr to all peers.
func (t *MemTransport) Unisolate(addr string) {
	t.mu.Lock()
	defer t.mu.Unlock()
	delete(t.isolated, addr)
}

// SetLatency configures simulated one-way/RTT delay for small Call RPCs from
// fromAddr to toAddr. Use empty fromAddr to match all senders to toAddr.
func (t *MemTransport) SetLatency(fromAddr, toAddr string, d time.Duration) {
	t.mu.Lock()
	defer t.mu.Unlock()
	if d <= 0 {
		delete(t.latency, linkKey{from: fromAddr, to: toAddr})
	} else {
		t.latency[linkKey{from: fromAddr, to: toAddr}] = d
	}
}

// SetBulkLatency configures simulated delay for CallBulk RPCs from fromAddr to
// toAddr. Use empty fromAddr to match all senders to toAddr.
func (t *MemTransport) SetBulkLatency(fromAddr, toAddr string, d time.Duration) {
	t.mu.Lock()
	defer t.mu.Unlock()
	if d <= 0 {
		delete(t.bulkLatency, linkKey{from: fromAddr, to: toAddr})
	} else {
		t.bulkLatency[linkKey{from: fromAddr, to: toAddr}] = d
	}
}

// SetDropHook installs an optional hook invoked on every RPC call.
func (t *MemTransport) SetDropHook(fn DropHook) {
	t.mu.Lock()
	defer t.mu.Unlock()
	t.dropHook = fn
}

// Client returns an RPCTransport scoped to fromAddr so directional partitions
// and per-link latencies apply accurately.
func (t *MemTransport) Client(fromAddr string) RPCTransport {
	return &memTransportClient{
		t:        t,
		fromAddr: fromAddr,
	}
}

// Call dispatches a latency-sensitive RPC with an unspecified sender address.
func (t *MemTransport) Call(ctx context.Context, addr string, msgID uint8, payload []byte) (uint8, []byte, error) {
	return t.dispatch(ctx, "", addr, msgID, payload, false)
}

// CallBulk dispatches a bulk RPC with an unspecified sender address.
func (t *MemTransport) CallBulk(ctx context.Context, addr string, msgID uint8, payload []byte) (uint8, []byte, error) {
	return t.dispatch(ctx, "", addr, msgID, payload, true)
}

type memTransportClient struct {
	t        *MemTransport
	fromAddr string
}

func (c *memTransportClient) Call(ctx context.Context, addr string, msgID uint8, payload []byte) (uint8, []byte, error) {
	return c.t.dispatch(ctx, c.fromAddr, addr, msgID, payload, false)
}

func (c *memTransportClient) CallBulk(ctx context.Context, addr string, msgID uint8, payload []byte) (uint8, []byte, error) {
	return c.t.dispatch(ctx, c.fromAddr, addr, msgID, payload, true)
}

func (t *MemTransport) dispatch(
	ctx context.Context,
	fromAddr string,
	toAddr string,
	msgID uint8,
	payload []byte,
	bulk bool,
) (uint8, []byte, error) {
	if err := ctx.Err(); err != nil {
		return 0, nil, err
	}

	t.mu.RLock()
	blocked := t.isolated[toAddr] || (fromAddr != "" && t.isolated[fromAddr]) ||
		t.partitioned[linkKey{from: fromAddr, to: toAddr}] ||
		t.partitioned[linkKey{from: "", to: toAddr}]
	handler := t.handlers[toAddr]
	hook := t.dropHook
	var delay time.Duration
	if bulk {
		if d, ok := t.bulkLatency[linkKey{from: fromAddr, to: toAddr}]; ok {
			delay = d
		} else if d, ok := t.bulkLatency[linkKey{from: "", to: toAddr}]; ok {
			delay = d
		}
	} else {
		if d, ok := t.latency[linkKey{from: fromAddr, to: toAddr}]; ok {
			delay = d
		} else if d, ok := t.latency[linkKey{from: "", to: toAddr}]; ok {
			delay = d
		}
	}
	t.mu.RUnlock()

	if blocked || handler == nil {
		return 0, nil, fmt.Errorf("%w: %s", ErrPeerUnavailable, toAddr)
	}
	if hook != nil {
		if err := hook(fromAddr, toAddr, msgID, payload, bulk); err != nil {
			return 0, nil, err
		}
	}

	if delay > 0 {
		if err := sleepClock(ctx, t.clock, delay); err != nil {
			return 0, nil, err
		}
	}

	// Copy payload defensively to match network serialization isolation.
	reqCopy := make([]byte, len(payload))
	copy(reqCopy, payload)

	respID, respPayload, err := handler(ctx, msgID, reqCopy)
	if err != nil {
		return respID, nil, err
	}
	respCopy := make([]byte, len(respPayload))
	copy(respCopy, respPayload)
	return respID, respCopy, nil
}

// sleepClock waits for d on clock or until ctx is cancelled.
func sleepClock(ctx context.Context, clock sys.Clock, d time.Duration) error {
	if d <= 0 {
		return ctx.Err()
	}
	if err := ctx.Err(); err != nil {
		return err
	}
	ch := make(chan struct{})
	timer := clock.AfterFunc(d, func() {
		close(ch)
	})
	select {
	case <-ch:
		return nil
	case <-ctx.Done():
		timer.Stop()
		return ctx.Err()
	}
}

// withClockTimeout derives a child context that cancels after d on clock.
func withClockTimeout(parent context.Context, clock sys.Clock, d time.Duration) (context.Context, context.CancelFunc) {
	if d <= 0 {
		return context.WithCancel(parent)
	}
	// TCP applies its read timeout when the context has no deadline.
	// a simulated clock can advance independently of the socket clock.
	if _, real := clock.(*sys.RealClock); real {
		return context.WithTimeout(parent, d)
	}
	ctx, cancel := context.WithCancelCause(parent)
	timer := clock.AfterFunc(d, func() {
		cancel(context.DeadlineExceeded)
	})
	return ctx, func() {
		timer.Stop()
		cancel(context.Canceled)
	}
}
