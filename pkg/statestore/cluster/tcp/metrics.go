package tcp

import (
	"crypto/tls"
	"errors"
	"net"
	"strings"
	"sync"
	"sync/atomic"
)

const (
	// byteStripes is how many cache-line-padded byte counters streams on a
	// Transport share. Each stream writes to a single stripe assigned at
	// creation so streams on different cores rarely contend on the same cache
	// line.
	byteStripes = 16
)

const (
	dialOK = iota
	dialFailed
	dialCanceled
	// dialAuthFailed is a dial whose TLS handshake or auth token check failed,
	// separating credential or certificate mismatches from network outages.
	dialAuthFailed
	dialResultCount
)

// byteCounter holds the bytes sent and received by a subset of streams on its
// own 64-byte cache line.
type byteCounter struct {
	sent     atomic.Int64
	received atomic.Int64
	_        [48]byte
}

// transportStats holds per-Transport counters and striped byte accumulators.
type transportStats struct {
	bytes [byteStripes]byteCounter
	next  atomic.Uint32

	controlRequests  atomic.Uint64
	bulkRequests     atomic.Uint64
	chunksSent       atomic.Uint64
	chunksRecv       atomic.Uint64
	errors           atomic.Uint64
	connections      atomic.Int64
	dials            [dialResultCount]atomic.Int64
	cancelFramesSent atomic.Int64
	cancelFramesRecv atomic.Int64
	overloaded       atomic.Int64

	// drainMu serializes DrainMetricDeltas so periodic OTel/Prometheus export
	// observes exact counter deltas without resetting cumulative totals read
	// by MetricsSnapshot or Stats.
	drainMu           sync.Mutex
	drainedSent       int64
	drainedRecv       int64
	drainedDials      [dialResultCount]int64
	drainedCanSent    int64
	drainedCanRecv    int64
	drainedOverloaded int64
}

// counter returns a cache-line-padded byte counter stripe for a new stream.
func (s *transportStats) counter() *byteCounter {
	return &s.bytes[s.next.Add(1)%byteStripes]
}

func (s *transportStats) totalBytes() (sent, recv int64) {
	for i := range s.bytes {
		sent += s.bytes[i].sent.Load()
		recv += s.bytes[i].received.Load()
	}
	return sent, recv
}

// classifyDialError returns dialAuthFailed for TLS/auth handshake errors and
// dialFailed for all other non-canceled dial failures.
func classifyDialError(err error) int {
	var (
		verify *tls.CertificateVerificationError
		header tls.RecordHeaderError
		alert  tls.AlertError
		op     *net.OpError
	)
	switch {
	case errors.Is(err, ErrAuthFailed),
		errors.As(err, &verify),
		errors.As(err, &header),
		errors.As(err, &alert),
		errors.As(err, &op) && op.Op == "remote error",
		errors.Is(err, ErrBadHandshake) && strings.Contains(err.Error(), "remote error: tls:"):
		return dialAuthFailed
	}
	return dialFailed
}

// TransportMetricsSnapshot is a non-destructive point-in-time snapshot of
// cumulative counters and live gauges for a Transport.
type TransportMetricsSnapshot struct {
	Connections        int64
	SentBytes          int64
	ReceivedBytes      int64
	DialsOK            int64
	DialsFailed        int64
	DialsCanceled      int64
	DialsAuthFailed    int64
	CancelFramesSent   int64
	CancelFramesRecv   int64
	Overloaded         int64 `json:"overloaded"`
	ControlSlotsInUse  int
	ControlSlotsCap    int
	ReplSlotsInUse     int
	ReplSlotsCap       int
	CoordSlotsInUse    int
	CoordSlotsCap      int
	BulkSlotsInUse     int
	BulkSlotsCap       int
	ReplBulkSlotsInUse int
	ReplBulkSlotsCap   int
	BulkRecvBytesUsed  int64
	BulkRecvBytesLimit int64
}

// TransportMetricDeltas holds counter increments observed since the previous
// DrainMetricDeltas call.
type TransportMetricDeltas struct {
	SentBytes        int64
	ReceivedBytes    int64
	DialsOK          int64
	DialsFailed      int64
	DialsCanceled    int64
	DialsAuthFailed  int64
	CancelFramesSent int64
	CancelFramesRecv int64
	Overloaded       int64
}

// MetricsSnapshot returns a non-destructive snapshot of cumulative transport
// counters and live connection/handler-slot gauges.
func (t *Transport) MetricsSnapshot() TransportMetricsSnapshot {
	sent, recv := t.stats.totalBytes()
	var bulkRecvUsed, bulkRecvLimit int64
	if t.nodeBulkRecvBudget != nil {
		bulkRecvUsed = t.nodeBulkRecvBudget.used.Load()
		bulkRecvLimit = t.nodeBulkRecvBudget.limit
	}
	return TransportMetricsSnapshot{
		Connections:        t.stats.connections.Load(),
		SentBytes:          sent,
		ReceivedBytes:      recv,
		DialsOK:            t.stats.dials[dialOK].Load(),
		DialsFailed:        t.stats.dials[dialFailed].Load(),
		DialsCanceled:      t.stats.dials[dialCanceled].Load(),
		DialsAuthFailed:    t.stats.dials[dialAuthFailed].Load(),
		CancelFramesSent:   t.stats.cancelFramesSent.Load(),
		CancelFramesRecv:   t.stats.cancelFramesRecv.Load(),
		Overloaded:         t.stats.overloaded.Load(),
		ControlSlotsInUse:  len(t.controlHandlerSem),
		ControlSlotsCap:    cap(t.controlHandlerSem),
		ReplSlotsInUse:     len(t.replHandlerSem),
		ReplSlotsCap:       cap(t.replHandlerSem),
		CoordSlotsInUse:    len(t.coordHandlerSem),
		CoordSlotsCap:      cap(t.coordHandlerSem),
		BulkSlotsInUse:     len(t.bulkHandlerSem),
		BulkSlotsCap:       cap(t.bulkHandlerSem),
		ReplBulkSlotsInUse: len(t.replBulkHandlerSem),
		ReplBulkSlotsCap:   cap(t.replBulkHandlerSem),
		BulkRecvBytesUsed:  bulkRecvUsed,
		BulkRecvBytesLimit: bulkRecvLimit,
	}
}

// DrainMetricDeltas returns the counter increments observed since the previous
// DrainMetricDeltas call without modifying cumulative totals returned by
// MetricsSnapshot or Stats.
func (t *Transport) DrainMetricDeltas() TransportMetricDeltas {
	s := &t.stats
	s.drainMu.Lock()
	defer s.drainMu.Unlock()

	sent, recv := s.totalBytes()
	var dials [dialResultCount]int64
	for i := range dials {
		dials[i] = s.dials[i].Load()
	}
	canSent := s.cancelFramesSent.Load()
	canRecv := s.cancelFramesRecv.Load()
	overloaded := s.overloaded.Load()

	deltas := TransportMetricDeltas{
		SentBytes:        sent - s.drainedSent,
		ReceivedBytes:    recv - s.drainedRecv,
		DialsOK:          dials[dialOK] - s.drainedDials[dialOK],
		DialsFailed:      dials[dialFailed] - s.drainedDials[dialFailed],
		DialsCanceled:    dials[dialCanceled] - s.drainedDials[dialCanceled],
		DialsAuthFailed:  dials[dialAuthFailed] - s.drainedDials[dialAuthFailed],
		CancelFramesSent: canSent - s.drainedCanSent,
		CancelFramesRecv: canRecv - s.drainedCanRecv,
		Overloaded:       overloaded - s.drainedOverloaded,
	}

	s.drainedSent = sent
	s.drainedRecv = recv
	s.drainedDials = dials
	s.drainedCanSent = canSent
	s.drainedCanRecv = canRecv
	s.drainedOverloaded = overloaded
	return deltas
}
