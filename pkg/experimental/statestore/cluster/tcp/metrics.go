package tcp

import (
	"crypto/tls"
	"errors"
	"net"
	"strings"
	"sync"
	"sync/atomic"
	"time"
)

const (
	// Overload lane indices for TransportMetricDeltas.OverloadedByLaneReason
	// and OverloadLaneNames.
	OverloadLaneControl = iota
	OverloadLaneBulk
	OverloadLaneRepl
	OverloadLaneCoord
	OverloadLaneWatch
	OverloadLaneCount
)

const (
	// Overload reason indices for TransportMetricDeltas.OverloadedByLaneReason
	// and OverloadReasonNames.
	OverloadReasonBulkRecvBudget = iota
	OverloadReasonPendingBudget
	OverloadReasonQueueSaturated
	OverloadReasonCount
)

// OverloadLaneNames maps OverloadLane* indices to low-cardinality label values.
var OverloadLaneNames = [OverloadLaneCount]string{
	OverloadLaneControl: "control",
	OverloadLaneBulk:    "bulk",
	OverloadLaneRepl:    "repl",
	OverloadLaneCoord:   "coord",
	OverloadLaneWatch:   "watch",
}

// OverloadReasonNames maps OverloadReason* indices to low-cardinality label values.
var OverloadReasonNames = [OverloadReasonCount]string{
	OverloadReasonBulkRecvBudget: "bulk_recv_budget",
	OverloadReasonPendingBudget:  "pending_budget",
	OverloadReasonQueueSaturated: "overload_queue_saturated",
}

const tcpWarnLogInterval = 5 * time.Second

type tcpLogLimiter struct {
	lastNS     atomic.Int64
	suppressed atomic.Uint64
}

func (l *tcpLogLimiter) allow(interval time.Duration) (bool, uint64) {
	now := time.Now().UnixNano()
	last := l.lastNS.Load()
	if last != 0 && now-last < int64(interval) {
		l.suppressed.Add(1)
		return false, 0
	}
	if !l.lastNS.CompareAndSwap(last, now) {
		l.suppressed.Add(1)
		return false, 0
	}
	return true, l.suppressed.Swap(0)
}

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

// byteCounter contains the bytes sent and received by a subset of streams on its
// own 64-byte cache line.
type byteCounter struct {
	sent     atomic.Int64
	received atomic.Int64
	_        [48]byte
}

// transportStats contains per-Transport counters and striped byte accumulators.
type transportStats struct {
	bytes [byteStripes]byteCounter
	next  atomic.Uint32

	controlRequests  atomic.Uint64
	bulkRequests     atomic.Uint64
	chunksSent       atomic.Uint64
	chunksRecv       atomic.Uint64
	errors           atomic.Uint64
	acceptErrors     atomic.Uint64
	streamErrors     atomic.Uint64
	connections      atomic.Int64
	dials            [dialResultCount]atomic.Int64
	cancelFramesSent atomic.Int64
	cancelFramesRecv atomic.Int64
	overloaded       atomic.Int64

	bulkRecvRejects        atomic.Int64
	pendingBudgetRejects   atomic.Int64
	overloadQueueKills     atomic.Int64
	overloadedByLaneReason [OverloadLaneCount][OverloadReasonCount]atomic.Int64

	lastDialErr   atomic.Pointer[string]
	lastAcceptErr atomic.Pointer[string]

	acceptErrLog    tcpLogLimiter
	dialErrLog      tcpLogLimiter
	overloadKillLog tcpLogLimiter

	// drainMu serializes DrainMetricDeltas so periodic OTel/Prometheus export
	// observes exact counter deltas without resetting cumulative totals read
	// by MetricsSnapshot or Stats.
	drainMu                sync.Mutex
	drainedSent            int64
	drainedRecv            int64
	drainedDials           [dialResultCount]int64
	drainedCanSent         int64
	drainedCanRecv         int64
	drainedOverloaded      int64
	drainedErrors          uint64
	drainedAcceptErrors    uint64
	drainedStreamErrors    uint64
	drainedBulkRecvRejects int64
	drainedPendingRejects  int64
	drainedQueueKills      int64
	drainedByLaneReason    [OverloadLaneCount][OverloadReasonCount]int64
}

func (s *transportStats) setLastDialErr(err error) {
	if err == nil {
		return
	}
	msg := err.Error()
	s.lastDialErr.Store(&msg)
}

func (s *transportStats) setLastAcceptErr(err error) {
	if err == nil {
		return
	}
	msg := err.Error()
	s.lastAcceptErr.Store(&msg)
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
	Connections            int64
	SentBytes              int64
	ReceivedBytes          int64
	DialsOK                int64
	DialsFailed            int64
	DialsCanceled          int64
	DialsAuthFailed        int64
	CancelFramesSent       int64
	CancelFramesRecv       int64
	Overloaded             int64 `json:"overloaded"`
	Errors                 uint64
	AcceptErrors           uint64
	StreamErrors           uint64
	BulkRecvRejects        int64
	PendingBudgetRejects   int64
	OverloadQueueKills     int64
	OverloadedByLaneReason map[string]map[string]int64 `json:"overloaded_by_lane_reason,omitempty"`
	LastDialErr            string
	LastAcceptErr          string
	ControlSlotsInUse      int
	ControlSlotsCap        int
	ReplSlotsInUse         int
	ReplSlotsCap           int
	CoordSlotsInUse        int
	CoordSlotsCap          int
	WatchSlotsInUse        int
	WatchSlotsCap          int
	BulkSlotsInUse         int
	BulkSlotsCap           int
	ReplBulkSlotsInUse     int
	ReplBulkSlotsCap       int
	BulkRecvBytesUsed      int64
	BulkRecvBytesLimit     int64
}

// TransportMetricDeltas contains counter increments observed since the previous
// DrainMetricDeltas call. All fields are comparable value types.
type TransportMetricDeltas struct {
	SentBytes              int64
	ReceivedBytes          int64
	DialsOK                int64
	DialsFailed            int64
	DialsCanceled          int64
	DialsAuthFailed        int64
	CancelFramesSent       int64
	CancelFramesRecv       int64
	Overloaded             int64
	Errors                 int64
	AcceptErrors           int64
	StreamErrors           int64
	BulkRecvRejects        int64
	PendingBudgetRejects   int64
	OverloadQueueKills     int64
	OverloadedByLaneReason [OverloadLaneCount][OverloadReasonCount]int64
}

// MetricsSnapshot returns a non-destructive snapshot of cumulative transport
// counters and live connection/handler-slot gauges.
func (t *Transport) MetricsSnapshot() TransportMetricsSnapshot {
	sent, recv := t.stats.totalBytes()
	var bulkRecvUsed, bulkRecvLimit int64
	if t.nodeBulkRecvBudget != nil {
		bulkRecvUsed = t.nodeBulkRecvBudget.usedBytes()
		bulkRecvLimit = t.nodeBulkRecvBudget.limit
	}
	var byLaneReason map[string]map[string]int64
	for lane := range OverloadLaneCount {
		for reason := range OverloadReasonCount {
			n := t.stats.overloadedByLaneReason[lane][reason].Load()
			if n == 0 {
				continue
			}
			if byLaneReason == nil {
				byLaneReason = make(map[string]map[string]int64)
			}
			laneName := OverloadLaneNames[lane]
			if byLaneReason[laneName] == nil {
				byLaneReason[laneName] = make(map[string]int64)
			}
			byLaneReason[laneName][OverloadReasonNames[reason]] = n
		}
	}
	var lastDialErr, lastAcceptErr string
	if p := t.stats.lastDialErr.Load(); p != nil {
		lastDialErr = *p
	}
	if p := t.stats.lastAcceptErr.Load(); p != nil {
		lastAcceptErr = *p
	}
	return TransportMetricsSnapshot{
		Connections:            t.stats.connections.Load(),
		SentBytes:              sent,
		ReceivedBytes:          recv,
		DialsOK:                t.stats.dials[dialOK].Load(),
		DialsFailed:            t.stats.dials[dialFailed].Load(),
		DialsCanceled:          t.stats.dials[dialCanceled].Load(),
		DialsAuthFailed:        t.stats.dials[dialAuthFailed].Load(),
		CancelFramesSent:       t.stats.cancelFramesSent.Load(),
		CancelFramesRecv:       t.stats.cancelFramesRecv.Load(),
		Overloaded:             t.stats.overloaded.Load(),
		Errors:                 t.stats.errors.Load(),
		AcceptErrors:           t.stats.acceptErrors.Load(),
		StreamErrors:           t.stats.streamErrors.Load(),
		BulkRecvRejects:        t.stats.bulkRecvRejects.Load(),
		PendingBudgetRejects:   t.stats.pendingBudgetRejects.Load(),
		OverloadQueueKills:     t.stats.overloadQueueKills.Load(),
		OverloadedByLaneReason: byLaneReason,
		LastDialErr:            lastDialErr,
		LastAcceptErr:          lastAcceptErr,
		ControlSlotsInUse:      len(t.controlHandlerSem),
		ControlSlotsCap:        cap(t.controlHandlerSem),
		ReplSlotsInUse:         len(t.replHandlerSem),
		ReplSlotsCap:           cap(t.replHandlerSem),
		CoordSlotsInUse:        len(t.coordHandlerSem),
		CoordSlotsCap:          cap(t.coordHandlerSem),
		WatchSlotsInUse:        len(t.watches.slots),
		WatchSlotsCap:          cap(t.watches.slots),
		BulkSlotsInUse:         len(t.bulkHandlerSem),
		BulkSlotsCap:           cap(t.bulkHandlerSem),
		ReplBulkSlotsInUse:     len(t.replBulkHandlerSem),
		ReplBulkSlotsCap:       cap(t.replBulkHandlerSem),
		BulkRecvBytesUsed:      bulkRecvUsed,
		BulkRecvBytesLimit:     bulkRecvLimit,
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
	errs := s.errors.Load()
	acceptErrs := s.acceptErrors.Load()
	streamErrs := s.streamErrors.Load()
	bulkRecvRejects := s.bulkRecvRejects.Load()
	pendingRejects := s.pendingBudgetRejects.Load()
	queueKills := s.overloadQueueKills.Load()

	var curByLaneReason [OverloadLaneCount][OverloadReasonCount]int64
	var deltaByLaneReason [OverloadLaneCount][OverloadReasonCount]int64
	for lane := range OverloadLaneCount {
		for reason := range OverloadReasonCount {
			v := s.overloadedByLaneReason[lane][reason].Load()
			curByLaneReason[lane][reason] = v
			deltaByLaneReason[lane][reason] = v - s.drainedByLaneReason[lane][reason]
		}
	}

	deltas := TransportMetricDeltas{
		SentBytes:              sent - s.drainedSent,
		ReceivedBytes:          recv - s.drainedRecv,
		DialsOK:                dials[dialOK] - s.drainedDials[dialOK],
		DialsFailed:            dials[dialFailed] - s.drainedDials[dialFailed],
		DialsCanceled:          dials[dialCanceled] - s.drainedDials[dialCanceled],
		DialsAuthFailed:        dials[dialAuthFailed] - s.drainedDials[dialAuthFailed],
		CancelFramesSent:       canSent - s.drainedCanSent,
		CancelFramesRecv:       canRecv - s.drainedCanRecv,
		Overloaded:             overloaded - s.drainedOverloaded,
		Errors:                 int64(errs - s.drainedErrors),
		AcceptErrors:           int64(acceptErrs - s.drainedAcceptErrors),
		StreamErrors:           int64(streamErrs - s.drainedStreamErrors),
		BulkRecvRejects:        bulkRecvRejects - s.drainedBulkRecvRejects,
		PendingBudgetRejects:   pendingRejects - s.drainedPendingRejects,
		OverloadQueueKills:     queueKills - s.drainedQueueKills,
		OverloadedByLaneReason: deltaByLaneReason,
	}

	s.drainedSent = sent
	s.drainedRecv = recv
	s.drainedDials = dials
	s.drainedCanSent = canSent
	s.drainedCanRecv = canRecv
	s.drainedOverloaded = overloaded
	s.drainedErrors = errs
	s.drainedAcceptErrors = acceptErrs
	s.drainedStreamErrors = streamErrs
	s.drainedBulkRecvRejects = bulkRecvRejects
	s.drainedPendingRejects = pendingRejects
	s.drainedQueueKills = queueKills
	s.drainedByLaneReason = curByLaneReason
	return deltas
}
