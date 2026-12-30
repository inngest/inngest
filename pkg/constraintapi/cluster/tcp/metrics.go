package tcp

import (
	"context"
	"sync"
	"sync/atomic"
	"time"

	"github.com/inngest/inngest/pkg/constraintapi/cluster/internal/storemetrics"
	"github.com/inngest/inngest/pkg/telemetry/metrics"
)

const (
	// byteStripes is how many byte counters the streams share.  a stream
	// writes one of them, so streams on different cores rarely write the
	// same cache line.
	byteStripes = 16
	// metricsEvery is how often the process sends the transport metrics.
	metricsEvery = time.Second
)

const (
	dialOK = iota
	dialFailed
	dialCanceled
	// dialAuthFailed is a dial whose TLS handshake or password check failed.
	// a wrong password or certificate then shows apart from a network outage.
	dialAuthFailed
)

var dialNames = [...]string{"ok", "failed", "canceled", "auth_failed"}

// byteCounter is the bytes some streams wrote and read, on its own cache
// line.
type byteCounter struct {
	sent     atomic.Int64
	received atomic.Int64
	_        [48]byte
}

// stats is the transport metrics of the process.  every Transport shares
// it, because the metrics have no tag that tells transports apart.
var stats transportStats

type transportStats struct {
	connections atomic.Int64
	dials       [len(dialNames)]atomic.Int64
	bytes       [byteStripes]byteCounter
	next        atomic.Uint32
	once        sync.Once
}

// counter returns the byte counter for a new stream.
func (t *transportStats) counter() *byteCounter {
	return &t.bytes[t.next.Add(1)%byteStripes]
}

// start starts the goroutine that sends the metrics.  it runs until the
// process ends.
func (t *transportStats) start() {
	t.once.Do(func() {
		go func() {
			tick := time.NewTicker(metricsEvery)
			defer tick.Stop()
			for range tick.C {
				t.flush(context.Background())
			}
		}()
	})
}

func (t *transportStats) flush(ctx context.Context) {
	var sent, received int64
	for i := range t.bytes {
		sent += t.bytes[i].sent.Swap(0)
		received += t.bytes[i].received.Swap(0)
	}
	counter := func(fn func(context.Context, int64, metrics.CounterOpt), v int64, tags map[string]any) {
		if v != 0 {
			fn(ctx, v, metrics.CounterOpt{
				PkgName: storemetrics.PkgName,
				Tags:    tags,
			})
		}
	}
	counter(metrics.IncrConstraintStoreTransportSentBytesCounter, sent, nil)
	counter(metrics.IncrConstraintStoreTransportReceivedBytesCounter, received, nil)
	for i, name := range dialNames {
		counter(metrics.IncrConstraintStoreTransportDialsCounter, t.dials[i].Swap(0), map[string]any{"result": name})
	}
	metrics.GaugeConstraintStoreTransportConnections(ctx, t.connections.Load(), metrics.GaugeOpt{
		PkgName: storemetrics.PkgName,
	})
}
