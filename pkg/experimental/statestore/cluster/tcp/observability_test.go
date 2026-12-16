package tcp

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"log/slog"
	"net"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/inngest/inngest/pkg/logger"
)

type tcpLogBuf struct {
	mu  sync.Mutex
	buf bytes.Buffer
}

func (b *tcpLogBuf) Write(p []byte) (int, error) {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.buf.Write(p)
}

func (b *tcpLogBuf) String() string {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.buf.String()
}

type failingAcceptListener struct {
	failures atomic.Int32
	closed   chan struct{}
	once     sync.Once
}

func (l *failingAcceptListener) Accept() (net.Conn, error) {
	if l.failures.Add(1) <= 3 {
		return nil, errors.New("injected EMFILE")
	}
	<-l.closed
	return nil, net.ErrClosed
}

func (l *failingAcceptListener) Close() error {
	l.once.Do(func() { close(l.closed) })
	return nil
}

func (l *failingAcceptListener) Addr() net.Addr {
	return &net.TCPAddr{IP: net.IPv4(127, 0, 0, 1), Port: 0}
}

func TestAcceptLoopBackoffAndObservability(t *testing.T) {
	var logBuf tcpLogBuf
	prev := slog.Default()
	slog.SetDefault(slog.New(slog.NewTextHandler(&logBuf, &slog.HandlerOptions{Level: slog.LevelDebug})))
	t.Cleanup(func() { slog.SetDefault(prev) })

	tr := New(Config{})
	ln := &failingAcceptListener{closed: make(chan struct{})}
	tr.ln = ln
	tr.lnDone = make(chan struct{})

	start := time.Now()
	go tr.acceptLoop(ln, func(context.Context, uint8, []byte) (uint8, []byte, error) {
		return 0, nil, nil
	})

	deadline := time.Now().Add(2 * time.Second)
	for tr.MetricsSnapshot().AcceptErrors < 3 && time.Now().Before(deadline) {
		time.Sleep(5 * time.Millisecond)
	}
	elapsed := time.Since(start)
	_ = tr.Close()

	snap := tr.MetricsSnapshot()
	if snap.AcceptErrors < 3 {
		t.Fatalf("AcceptErrors = %d, want >= 3", snap.AcceptErrors)
	}
	if snap.Errors < 3 {
		t.Fatalf("Errors = %d, want >= 3", snap.Errors)
	}
	if !strings.Contains(snap.LastAcceptErr, "injected EMFILE") {
		t.Fatalf("LastAcceptErr = %q, want substring %q", snap.LastAcceptErr, "injected EMFILE")
	}
	// Exponential backoff: 10ms + 20ms + 40ms >= 60ms (allow slight scheduler slack).
	if elapsed < 25*time.Millisecond {
		t.Fatalf("acceptLoop failed 3 times too fast (%v), backoff missing", elapsed)
	}
	if got := strings.Count(logBuf.String(), "tcp: accept failed"); got != 1 {
		t.Fatalf("expected 1 rate-limited accept warn log, got %d:\n%s", got, logBuf.String())
	}

	deltas := tr.DrainMetricDeltas()
	if deltas.AcceptErrors < 3 {
		t.Fatalf("DrainMetricDeltas().AcceptErrors = %d, want >= 3", deltas.AcceptErrors)
	}
	if d2 := tr.DrainMetricDeltas(); d2 != (TransportMetricDeltas{}) {
		t.Fatalf("second DrainMetricDeltas = %+v, want zero", d2)
	}
}

func TestDialFailureLoggingAndLastDialErr(t *testing.T) {
	var logBuf tcpLogBuf
	prev := slog.Default()
	slog.SetDefault(slog.New(slog.NewTextHandler(&logBuf, &slog.HandlerOptions{Level: slog.LevelDebug})))
	t.Cleanup(func() { slog.SetDefault(prev) })

	// Bind and immediately close a loopback listener to get a guaranteed-refused port.
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatalf("net.Listen: %v", err)
	}
	addr := ln.Addr().String()
	_ = ln.Close()

	cli := New(Config{DialTimeout: 200 * time.Millisecond})
	defer func() { _ = cli.Close() }()

	_, _, err = cli.Call(context.Background(), addr, 1, []byte("hello"))
	if err == nil {
		t.Fatalf("expected dial error to closed port")
	}

	snap := cli.MetricsSnapshot()
	if snap.DialsFailed < 1 {
		t.Fatalf("DialsFailed = %d, want >= 1", snap.DialsFailed)
	}
	if snap.LastDialErr == "" {
		t.Fatalf("LastDialErr is empty, want non-empty")
	}
	if !strings.Contains(logBuf.String(), "tcp: outbound dial failed") {
		t.Fatalf("missing dial failure warning log:\n%s", logBuf.String())
	}
}

func TestOverloadReasonClassificationAndQueueSaturatedKill(t *testing.T) {
	var logBuf tcpLogBuf
	prev := slog.Default()
	slog.SetDefault(slog.New(slog.NewTextHandler(&logBuf, &slog.HandlerOptions{Level: slog.LevelDebug})))
	t.Cleanup(func() { slog.SetDefault(prev) })

	tr := New(Config{})
	defer func() { _ = tr.Close() }()

	// Build a minimal serverStream on a pipe to deterministically exercise
	// enqueueOverloaded across lanes, reasons, and queue saturation.
	c1, c2 := net.Pipe()
	defer func() { _ = c1.Close(); _ = c2.Close() }()

	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()

	tr.stats.connections.Add(1)
	ss := &serverStream{
		streamBase: streamBase{
			conn:     c1,
			lane:     laneBulk,
			stats:    &tr.stats,
			closed:   make(chan struct{}),
			overload: newOverloadQueue(4),
		},
		ctx:     ctx,
		cancel:  cancel,
		watches: &tr.watches,
	}

	// 1. bulk_recv_budget rejection on bulk lane.
	ss.enqueueOverloaded(1, 100, OverloadReasonBulkRecvBudget)
	// 2. pending_budget rejection on bulk lane.
	ss.enqueueOverloaded(1, 101, OverloadReasonPendingBudget)
	// 2b. pending_budget rejection on watch lane.
	ss.enqueueOverloaded(msgIDWatchTableReq, 102, OverloadReasonPendingBudget)

	snap := tr.MetricsSnapshot()
	if snap.BulkRecvRejects != 1 {
		t.Fatalf("BulkRecvRejects = %d, want 1", snap.BulkRecvRejects)
	}
	if snap.PendingBudgetRejects != 2 {
		t.Fatalf("PendingBudgetRejects = %d, want 2", snap.PendingBudgetRejects)
	}
	if snap.OverloadedByLaneReason["bulk"]["bulk_recv_budget"] != 1 {
		t.Fatalf("OverloadedByLaneReason[bulk][bulk_recv_budget] = %d, want 1", snap.OverloadedByLaneReason["bulk"]["bulk_recv_budget"])
	}
	if snap.OverloadedByLaneReason["bulk"]["pending_budget"] != 1 {
		t.Fatalf("OverloadedByLaneReason[bulk][pending_budget] = %d, want 1", snap.OverloadedByLaneReason["bulk"]["pending_budget"])
	}
	if snap.OverloadedByLaneReason["watch"]["pending_budget"] != 1 {
		t.Fatalf("OverloadedByLaneReason[watch][pending_budget] = %d, want 1", snap.OverloadedByLaneReason["watch"]["pending_budget"])
	}

	// Verify JSON serialization of TransportMetricsSnapshot works cleanly.
	if _, err := json.Marshal(snap); err != nil {
		t.Fatalf("json.Marshal(TransportMetricsSnapshot): %v", err)
	}

	// 3. Saturate overload queue (> cap=4) without draining.
	for i := uint64(200); i < uint64(210); i++ {
		ss.enqueueOverloaded(1, i, OverloadReasonBulkRecvBudget)
	}

	snap = tr.MetricsSnapshot()
	if snap.OverloadQueueKills != 1 {
		t.Fatalf("OverloadQueueKills = %d, want 1", snap.OverloadQueueKills)
	}
	if snap.OverloadedByLaneReason["bulk"]["overload_queue_saturated"] != 1 {
		t.Fatalf("OverloadedByLaneReason[bulk][overload_queue_saturated] = %d, want 1", snap.OverloadedByLaneReason["bulk"]["overload_queue_saturated"])
	}
	if snap.StreamErrors != 1 {
		t.Fatalf("StreamErrors = %d, want 1", snap.StreamErrors)
	}
	if !strings.Contains(logBuf.String(), "tcp: overload queue saturated; closing stream") {
		t.Fatalf("missing overload queue saturated warn log:\n%s", logBuf.String())
	}

	d := tr.DrainMetricDeltas()
	if d.OverloadQueueKills != 1 || d.StreamErrors != 1 ||
		d.OverloadedByLaneReason[OverloadLaneBulk][OverloadReasonQueueSaturated] != 1 ||
		d.OverloadedByLaneReason[OverloadLaneWatch][OverloadReasonPendingBudget] != 1 {
		t.Fatalf("unexpected DrainMetricDeltas: %+v", d)
	}
	if d2 := tr.DrainMetricDeltas(); d2 != (TransportMetricDeltas{}) {
		t.Fatalf("second DrainMetricDeltas = %+v, want zero", d2)
	}
}

func TestConfiguredLoggerReceivesTransportAndStreamWarnings(t *testing.T) {
	var defaultBuf, cfgBuf tcpLogBuf
	prev := slog.Default()
	slog.SetDefault(slog.New(slog.NewTextHandler(&defaultBuf, &slog.HandlerOptions{Level: slog.LevelDebug})))
	t.Cleanup(func() { slog.SetDefault(prev) })

	customLogger := logger.FromSlog(
		slog.New(slog.NewTextHandler(&cfgBuf, &slog.HandlerOptions{Level: slog.LevelDebug})),
		slog.LevelDebug,
	)

	// 1. Accept loop warning routes to cfg.Logger.
	tr := New(Config{Logger: customLogger})
	ln := &failingAcceptListener{closed: make(chan struct{})}
	tr.ln = ln
	tr.lnDone = make(chan struct{})
	go tr.acceptLoop(ln, func(context.Context, uint8, []byte) (uint8, []byte, error) {
		return 0, nil, nil
	})
	deadline := time.Now().Add(2 * time.Second)
	for tr.MetricsSnapshot().AcceptErrors < 1 && time.Now().Before(deadline) {
		time.Sleep(5 * time.Millisecond)
	}
	_ = tr.Close()

	// 2. Outbound dial failure warning routes to cfg.Logger.
	closedLn, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatalf("net.Listen: %v", err)
	}
	closedAddr := closedLn.Addr().String()
	_ = closedLn.Close()

	cli := New(Config{DialTimeout: 200 * time.Millisecond, Logger: customLogger})
	defer func() { _ = cli.Close() }()
	_, _, _ = cli.Call(context.Background(), closedAddr, 1, []byte("hello"))

	// 3. Overload queue saturation warning routes to cfg.Logger.
	c1, c2 := net.Pipe()
	defer func() { _ = c1.Close(); _ = c2.Close() }()
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	cli.stats.connections.Add(1)
	ss := &serverStream{
		streamBase: streamBase{
			conn:     c1,
			lane:     laneBulk,
			logr:     customLogger,
			stats:    &cli.stats,
			closed:   make(chan struct{}),
			overload: newOverloadQueue(2),
		},
		ctx:    ctx,
		cancel: cancel,
	}
	for i := uint64(1); i <= 4; i++ {
		ss.enqueueOverloaded(1, i, OverloadReasonBulkRecvBudget)
	}

	gotCfg := cfgBuf.String()
	for _, want := range []string{
		"tcp: accept failed",
		"tcp: outbound dial failed",
		"tcp: overload queue saturated; closing stream",
	} {
		if !strings.Contains(gotCfg, want) {
			t.Fatalf("cfg.Logger missing %q:\n%s", want, gotCfg)
		}
	}
	if defaultBuf.String() != "" {
		t.Fatalf("expected slog.Default() to receive no logs when cfg.Logger is set, got:\n%s", defaultBuf.String())
	}
}
