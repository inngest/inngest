package tcp

import (
	"context"
	"crypto/tls"
	"encoding/json"
	"errors"
	"net"
	"sync"
	"sync/atomic"
	"testing"
	"time"
	"unsafe"
)

func TestByteCounterCacheLineSizeAndStriping(t *testing.T) {
	if sz := unsafe.Sizeof(byteCounter{}); sz != 64 {
		t.Fatalf("sizeof(byteCounter) = %d, want 64", sz)
	}

	var s transportStats
	seen := make(map[*byteCounter]int, byteStripes)
	for range byteStripes * 2 {
		c := s.counter()
		seen[c]++
	}
	if len(seen) != byteStripes {
		t.Fatalf("unique stripes = %d, want %d", len(seen), byteStripes)
	}
	for c, n := range seen {
		if n != 2 {
			t.Fatalf("stripe %p hit %d times, want 2", c, n)
		}
	}
}

func TestTransportMetricsBytesConnectionsAndDrain(t *testing.T) {
	srv := New(Config{})
	addr, err := srv.Listen("127.0.0.1:0", func(ctx context.Context, msgID uint8, payload []byte) (uint8, []byte, error) {
		return msgID, payload, nil
	})
	if err != nil {
		t.Fatalf("Listen: %v", err)
	}
	defer func() { _ = srv.Close() }()

	cli := New(Config{
		ControlStreamsPerNode: 2,
		BulkStreamsPerNode:    1,
	})
	defer func() { _ = cli.Close() }()

	// An unrelated transport must remain at zero (no process-wide cross-contamination).
	other := New(Config{})
	defer func() { _ = other.Close() }()

	ctx := context.Background()
	ctrlPayload := makePattern(512, 1)
	for range 4 {
		if _, _, err := cli.Call(ctx, addr, 100, ctrlPayload); err != nil {
			t.Fatalf("Call(control): %v", err)
		}
	}
	bulkPayload := makePattern(128<<10, 2)
	if _, _, err := cli.CallBulk(ctx, addr, 101, bulkPayload); err != nil {
		t.Fatalf("CallBulk: %v", err)
	}

	cliSnap := cli.MetricsSnapshot()
	srvSnap := srv.MetricsSnapshot()
	cliStats := cli.Stats()
	srvStats := srv.Stats()

	if cliSnap.Connections != 3 {
		t.Fatalf("client Connections = %d, want 3 (2 control + 1 bulk)", cliSnap.Connections)
	}
	if srvSnap.Connections != 3 {
		t.Fatalf("server Connections = %d, want 3", srvSnap.Connections)
	}
	if cliSnap.DialsOK != 3 {
		t.Fatalf("client DialsOK = %d, want 3", cliSnap.DialsOK)
	}
	if cliSnap.SentBytes <= 0 || cliSnap.ReceivedBytes <= 0 {
		t.Fatalf("expected non-zero client byte counters, got sent=%d recv=%d", cliSnap.SentBytes, cliSnap.ReceivedBytes)
	}
	if cliSnap.SentBytes != srvSnap.ReceivedBytes {
		t.Fatalf("client SentBytes (%d) != server ReceivedBytes (%d)", cliSnap.SentBytes, srvSnap.ReceivedBytes)
	}
	if srvSnap.SentBytes != cliSnap.ReceivedBytes {
		t.Fatalf("server SentBytes (%d) != client ReceivedBytes (%d)", srvSnap.SentBytes, cliSnap.ReceivedBytes)
	}
	if uint64(cliSnap.SentBytes) != cliStats.BytesSent || uint64(cliSnap.ReceivedBytes) != cliStats.BytesRecv {
		t.Fatalf("client Stats bytes (%d/%d) != MetricsSnapshot (%d/%d)",
			cliStats.BytesSent, cliStats.BytesRecv, cliSnap.SentBytes, cliSnap.ReceivedBytes)
	}
	if uint64(srvSnap.SentBytes) != srvStats.BytesSent || uint64(srvSnap.ReceivedBytes) != srvStats.BytesRecv {
		t.Fatalf("server Stats bytes (%d/%d) != MetricsSnapshot (%d/%d)",
			srvStats.BytesSent, srvStats.BytesRecv, srvSnap.SentBytes, srvSnap.ReceivedBytes)
	}
	if otherSnap := other.MetricsSnapshot(); otherSnap.Connections != 0 || otherSnap.SentBytes != 0 || otherSnap.DialsOK != 0 {
		t.Fatalf("unrelated transport polluted: %+v", otherSnap)
	}

	// First drain returns full totals so far.
	d1 := cli.DrainMetricDeltas()
	if d1.SentBytes != cliSnap.SentBytes || d1.ReceivedBytes != cliSnap.ReceivedBytes || d1.DialsOK != 3 {
		t.Fatalf("first drain = %+v, want sent=%d recv=%d dialsOK=3", d1, cliSnap.SentBytes, cliSnap.ReceivedBytes)
	}
	// Second immediate drain is all zeros while cumulative snapshot is unchanged.
	d2 := cli.DrainMetricDeltas()
	if d2 != (TransportMetricDeltas{}) {
		t.Fatalf("second drain = %+v, want zero", d2)
	}
	if snapAfterDrain := cli.MetricsSnapshot(); snapAfterDrain.SentBytes != cliSnap.SentBytes || snapAfterDrain.DialsOK != cliSnap.DialsOK {
		t.Fatalf("MetricsSnapshot changed after drain: got %+v, want sent=%d dialsOK=%d",
			snapAfterDrain, cliSnap.SentBytes, cliSnap.DialsOK)
	}

	// One additional RPC increments delta by exactly one request+response frame.
	small := makePattern(64, 3)
	if _, _, err := cli.Call(ctx, addr, 100, small); err != nil {
		t.Fatalf("Call(small): %v", err)
	}
	wantFrameBytes := int64(frameHeaderSize + len(small))
	d3 := cli.DrainMetricDeltas()
	if d3.SentBytes != wantFrameBytes || d3.ReceivedBytes != wantFrameBytes || d3.DialsOK != 0 {
		t.Fatalf("third drain = %+v, want sent=%d recv=%d dialsOK=0", d3, wantFrameBytes, wantFrameBytes)
	}

	// Closing both transports returns Connections to 0 on both sides.
	if err := cli.Close(); err != nil {
		t.Fatalf("cli.Close: %v", err)
	}
	if err := srv.Close(); err != nil {
		t.Fatalf("srv.Close: %v", err)
	}
	if got := cli.MetricsSnapshot().Connections; got != 0 {
		t.Fatalf("client Connections after Close = %d, want 0", got)
	}
	if got := srv.MetricsSnapshot().Connections; got != 0 {
		t.Fatalf("server Connections after Close = %d, want 0", got)
	}
}

func TestTransportMetricsDialOutcomes(t *testing.T) {
	t.Run("failed_refused", func(t *testing.T) {
		// Bind and immediately close a listener to get a guaranteed refused port.
		ln, err := net.Listen("tcp", "127.0.0.1:0")
		if err != nil {
			t.Fatalf("net.Listen: %v", err)
		}
		closedAddr := ln.Addr().String()
		_ = ln.Close()

		cli := New(Config{DialTimeout: 500 * time.Millisecond})
		defer func() { _ = cli.Close() }()

		if _, _, err := cli.Call(context.Background(), closedAddr, 100, []byte("hi")); err == nil {
			t.Fatalf("expected dial error to closed port")
		}
		snap := cli.MetricsSnapshot()
		if snap.DialsFailed != 1 || snap.DialsOK != 0 || snap.DialsCanceled != 0 || snap.DialsAuthFailed != 0 {
			t.Fatalf("refused dial counts = %+v, want DialsFailed=1", snap)
		}
		d := cli.DrainMetricDeltas()
		if d.DialsFailed != 1 {
			t.Fatalf("drained DialsFailed = %d, want 1", d.DialsFailed)
		}
		if d2 := cli.DrainMetricDeltas(); d2.DialsFailed != 0 {
			t.Fatalf("second drained DialsFailed = %d, want 0", d2.DialsFailed)
		}
	})

	t.Run("canceled_during_handshake", func(t *testing.T) {
		// Accept TCP connection but never respond to handshake.
		ln, err := net.Listen("tcp", "127.0.0.1:0")
		if err != nil {
			t.Fatalf("net.Listen: %v", err)
		}
		defer func() { _ = ln.Close() }()

		accepted := make(chan net.Conn, 1)
		go func() {
			c, err := ln.Accept()
			if err == nil {
				accepted <- c
			}
		}()

		cli := New(Config{DialTimeout: 5 * time.Second})
		defer func() { _ = cli.Close() }()

		ctx, cancel := context.WithTimeout(context.Background(), 50*time.Millisecond)
		defer cancel()
		_, _, err = cli.Call(ctx, ln.Addr().String(), 100, []byte("hi"))
		if !errors.Is(err, context.DeadlineExceeded) {
			t.Fatalf("Call err = %v, want DeadlineExceeded", err)
		}

		select {
		case c := <-accepted:
			_ = c.Close()
		case <-time.After(time.Second):
		}

		snap := cli.MetricsSnapshot()
		if snap.DialsCanceled != 1 || snap.DialsOK != 0 || snap.DialsFailed != 0 || snap.DialsAuthFailed != 0 {
			t.Fatalf("canceled dial counts = %+v, want DialsCanceled=1", snap)
		}
	})

	t.Run("auth_failed_token_mismatch", func(t *testing.T) {
		srv := New(Config{AuthToken: "correct-secret"})
		addr, err := srv.Listen("127.0.0.1:0", func(ctx context.Context, msgID uint8, payload []byte) (uint8, []byte, error) {
			return msgID, payload, nil
		})
		if err != nil {
			t.Fatalf("Listen: %v", err)
		}
		defer func() { _ = srv.Close() }()

		cli := New(Config{AuthToken: "wrong-secret"})
		defer func() { _ = cli.Close() }()

		_, _, err = cli.Call(context.Background(), addr, 100, []byte("hi"))
		if !errors.Is(err, ErrAuthFailed) {
			t.Fatalf("Call err = %v, want ErrAuthFailed", err)
		}
		snap := cli.MetricsSnapshot()
		if snap.DialsAuthFailed != 1 || snap.DialsFailed != 0 || snap.DialsOK != 0 || snap.DialsCanceled != 0 {
			t.Fatalf("auth token mismatch dial counts = %+v, want DialsAuthFailed=1", snap)
		}
	})

	t.Run("auth_failed_untrusted_tls_ca", func(t *testing.T) {
		_, srvCert, srvKey := generateTestPKI(t, "localhost")
		otherCA, _, _ := generateTestPKI(t, "localhost")

		srvTLS, err := ServerTLSFromPEM(srvCert, srvKey)
		if err != nil {
			t.Fatalf("ServerTLSFromPEM: %v", err)
		}
		badCliTLS, err := ClientTLSFromCA(otherCA, "localhost")
		if err != nil {
			t.Fatalf("ClientTLSFromCA: %v", err)
		}

		srv := New(Config{ServerTLSConfig: srvTLS})
		addr, err := srv.Listen("127.0.0.1:0", func(ctx context.Context, msgID uint8, payload []byte) (uint8, []byte, error) {
			return msgID, payload, nil
		})
		if err != nil {
			t.Fatalf("Listen: %v", err)
		}
		defer func() { _ = srv.Close() }()

		cli := New(Config{ClientTLSConfig: badCliTLS})
		defer func() { _ = cli.Close() }()

		if _, _, err := cli.Call(context.Background(), addr, 100, []byte("hi")); err == nil {
			t.Fatalf("expected TLS verification error")
		}
		snap := cli.MetricsSnapshot()
		if snap.DialsAuthFailed != 1 || snap.DialsFailed != 0 {
			t.Fatalf("untrusted TLS CA dial counts = %+v, want DialsAuthFailed=1 DialsFailed=0", snap)
		}
	})

	t.Run("auth_failed_mtls_missing_client_cert", func(t *testing.T) {
		caPEM, certPEM, keyPEM := generateTestPKI(t, "localhost")
		srvTLS, _, err := PeerMTLSFromPEM(certPEM, keyPEM, caPEM, "localhost")
		if err != nil {
			t.Fatalf("PeerMTLSFromPEM: %v", err)
		}
		// Client trusts server CA, but presents no client certificate.
		cliTLS, err := ClientTLSFromCA(caPEM, "localhost")
		if err != nil {
			t.Fatalf("ClientTLSFromCA: %v", err)
		}

		srv := New(Config{ServerTLSConfig: srvTLS})
		addr, err := srv.Listen("127.0.0.1:0", func(ctx context.Context, msgID uint8, payload []byte) (uint8, []byte, error) {
			return msgID, payload, nil
		})
		if err != nil {
			t.Fatalf("Listen: %v", err)
		}
		defer func() { _ = srv.Close() }()

		cli := New(Config{ClientTLSConfig: cliTLS})
		defer func() { _ = cli.Close() }()

		if _, _, err := cli.Call(context.Background(), addr, 100, []byte("hi")); err == nil {
			t.Fatalf("expected mTLS client cert rejection error")
		}
		snap := cli.MetricsSnapshot()
		if snap.DialsAuthFailed != 1 || snap.DialsFailed != 0 {
			t.Fatalf("mTLS rejection dial counts = %+v, want DialsAuthFailed=1 DialsFailed=0", snap)
		}
	})

	t.Run("classify_tls_alert_error", func(t *testing.T) {
		if got := classifyDialError(tls.AlertError(42)); got != dialAuthFailed {
			t.Fatalf("classifyDialError(tls.AlertError) = %d, want dialAuthFailed", got)
		}
	})
}

func TestTransportMetricsCancelFrames(t *testing.T) {
	started := make(chan struct{}, 1)
	canceledOnServer := make(chan struct{}, 1)

	srv := New(Config{})
	addr, err := srv.Listen("127.0.0.1:0", func(ctx context.Context, msgID uint8, payload []byte) (uint8, []byte, error) {
		select {
		case started <- struct{}{}:
		default:
		}
		<-ctx.Done()
		select {
		case canceledOnServer <- struct{}{}:
		default:
		}
		return 0, nil, ctx.Err()
	})
	if err != nil {
		t.Fatalf("Listen: %v", err)
	}
	defer func() { _ = srv.Close() }()

	cli := New(Config{ControlStreamsPerNode: 1})
	defer func() { _ = cli.Close() }()

	ctx, cancel := context.WithCancel(context.Background())
	callDone := make(chan error, 1)
	go func() {
		_, _, err := cli.Call(ctx, addr, 100, []byte("slow"))
		callDone <- err
	}()

	select {
	case <-started:
	case <-time.After(3 * time.Second):
		t.Fatal("timed out waiting for server handler to start")
	}

	cancel()

	select {
	case err := <-callDone:
		if !errors.Is(err, context.Canceled) {
			t.Fatalf("Call err = %v, want context.Canceled", err)
		}
	case <-time.After(3 * time.Second):
		t.Fatal("timed out waiting for canceled Call to return")
	}

	select {
	case <-canceledOnServer:
	case <-time.After(3 * time.Second):
		t.Fatal("timed out waiting for server handler context cancellation")
	}

	cliSnap := cli.MetricsSnapshot()
	srvSnap := srv.MetricsSnapshot()
	if cliSnap.CancelFramesSent != 1 {
		t.Fatalf("client CancelFramesSent = %d, want 1", cliSnap.CancelFramesSent)
	}
	if srvSnap.CancelFramesRecv != 1 {
		t.Fatalf("server CancelFramesRecv = %d, want 1", srvSnap.CancelFramesRecv)
	}

	cliDelta := cli.DrainMetricDeltas()
	srvDelta := srv.DrainMetricDeltas()
	if cliDelta.CancelFramesSent != 1 || srvDelta.CancelFramesRecv != 1 {
		t.Fatalf("drained cancel deltas: cliSent=%d srvRecv=%d, want 1/1",
			cliDelta.CancelFramesSent, srvDelta.CancelFramesRecv)
	}
	if d2 := cli.DrainMetricDeltas(); d2.CancelFramesSent != 0 {
		t.Fatalf("second client drain CancelFramesSent = %d, want 0", d2.CancelFramesSent)
	}
}

func TestTransportMetricsChunkCancelFrame(t *testing.T) {
	srv := New(Config{})
	addr, err := srv.Listen("127.0.0.1:0", func(ctx context.Context, msgID uint8, payload []byte) (uint8, []byte, error) {
		return msgID, payload, nil
	})
	if err != nil {
		t.Fatalf("Listen: %v", err)
	}
	defer func() { _ = srv.Close() }()

	cli := New(Config{BulkStreamsPerNode: 1})
	defer func() { _ = cli.Close() }()

	// Establish the bulk stream with a normal RPC.
	if _, _, err := cli.CallBulk(context.Background(), addr, 101, []byte("ok")); err != nil {
		t.Fatalf("CallBulk: %v", err)
	}

	cli.peersMu.RLock()
	pool := cli.peers[addr]
	cli.peersMu.RUnlock()
	cs := pool.bulk[0].stream.Load()
	if cs == nil {
		t.Fatal("expected active bulk clientStream")
	}

	cs.enqueueChunkCancel(101, 999, 0, cs.fail)

	// Send a follow-up RPC on the same bulk stream as a barrier so the server
	// has definitely read and processed the chunk cancel frame before checking.
	if _, _, err := cli.CallBulk(context.Background(), addr, 101, []byte("barrier")); err != nil {
		t.Fatalf("CallBulk barrier: %v", err)
	}

	if got := cli.MetricsSnapshot().CancelFramesSent; got != 1 {
		t.Fatalf("client CancelFramesSent = %d, want 1", got)
	}
	if got := srv.MetricsSnapshot().CancelFramesRecv; got != 1 {
		t.Fatalf("server CancelFramesRecv = %d, want 1", got)
	}
}

func TestTransportMetricsHandlerSlotsUnderLoad(t *testing.T) {
	const (
		ctrlCap = 4
		replCap = 3
		bulkCap = 2
	)

	const (
		wantCtrl     = 2
		wantRepl     = 2
		wantBulk     = 1
		wantReplBulk = 1
		totalBlocked = wantCtrl + wantRepl + wantBulk + wantReplBulk
	)

	entered := make(chan struct{}, totalBlocked)
	release := make(chan struct{})

	srv := New(Config{
		MaxConcurrentHandlers:     ctrlCap,
		MaxConcurrentReplHandlers: replCap,
		MaxConcurrentBulkHandlers: bulkCap,
	})
	addr, err := srv.Listen("127.0.0.1:0", func(ctx context.Context, msgID uint8, payload []byte) (uint8, []byte, error) {
		entered <- struct{}{}
		<-release
		return msgID, nil, nil
	})
	if err != nil {
		t.Fatalf("Listen: %v", err)
	}
	defer func() { _ = srv.Close() }()

	initSnap := srv.MetricsSnapshot()
	if initSnap.ControlSlotsCap != ctrlCap || initSnap.ReplSlotsCap != replCap ||
		initSnap.BulkSlotsCap != bulkCap || initSnap.ReplBulkSlotsCap != min(replCap, bulkCap) {
		t.Fatalf("unexpected slot caps: %+v", initSnap)
	}
	if initSnap.ControlSlotsInUse != 0 || initSnap.ReplSlotsInUse != 0 ||
		initSnap.BulkSlotsInUse != 0 || initSnap.ReplBulkSlotsInUse != 0 {
		t.Fatalf("expected 0 initial slots in use: %+v", initSnap)
	}

	cli := New(Config{
		ControlStreamsPerNode: 2,
		BulkStreamsPerNode:    2,
	})
	defer func() { _ = cli.Close() }()

	var wg sync.WaitGroup
	startRPC := func(bulk bool, msgID uint8) {
		wg.Add(1)
		go func() {
			defer wg.Done()
			var err error
			if bulk {
				_, _, err = cli.CallBulk(context.Background(), addr, msgID, []byte("bulk"))
			} else {
				_, _, err = cli.Call(context.Background(), addr, msgID, []byte("ctrl"))
			}
			if err != nil {
				t.Errorf("RPC(bulk=%v msgID=%d): %v", bulk, msgID, err)
			}
		}()
	}

	// Normal control (msgID 100 -> controlHandlerSem).
	for range wantCtrl {
		startRPC(false, 100)
	}
	// Priority control (msgID 1 -> replHandlerSem).
	for range wantRepl {
		startRPC(false, 1)
	}
	// Normal bulk (msgID 101 -> bulkHandlerSem).
	for range wantBulk {
		startRPC(true, 101)
	}
	// Priority bulk (msgID 2 -> replBulkHandlerSem).
	for range wantReplBulk {
		startRPC(true, 2)
	}

	for range totalBlocked {
		select {
		case <-entered:
		case <-time.After(3 * time.Second):
			close(release)
			t.Fatal("timed out waiting for handlers to enter")
		}
	}

	loadSnap := srv.MetricsSnapshot()
	if loadSnap.ControlSlotsInUse != wantCtrl {
		t.Fatalf("ControlSlotsInUse = %d, want %d", loadSnap.ControlSlotsInUse, wantCtrl)
	}
	if loadSnap.ReplSlotsInUse != wantRepl {
		t.Fatalf("ReplSlotsInUse = %d, want %d", loadSnap.ReplSlotsInUse, wantRepl)
	}
	if loadSnap.BulkSlotsInUse != wantBulk {
		t.Fatalf("BulkSlotsInUse = %d, want %d", loadSnap.BulkSlotsInUse, wantBulk)
	}
	if loadSnap.ReplBulkSlotsInUse != wantReplBulk {
		t.Fatalf("ReplBulkSlotsInUse = %d, want %d", loadSnap.ReplBulkSlotsInUse, wantReplBulk)
	}

	close(release)
	wg.Wait()

	// Wait briefly for deferred semaphore releases on the server goroutines.
	deadline := time.Now().Add(2 * time.Second)
	for time.Now().Before(deadline) {
		s := srv.MetricsSnapshot()
		if s.ControlSlotsInUse == 0 && s.ReplSlotsInUse == 0 && s.BulkSlotsInUse == 0 && s.ReplBulkSlotsInUse == 0 {
			return
		}
		time.Sleep(5 * time.Millisecond)
	}
	t.Fatalf("handler slots did not return to 0 after completion: %+v", srv.MetricsSnapshot())
}

func TestTransportMetricsConcurrentRace(t *testing.T) {
	srv := New(Config{})
	addr, err := srv.Listen("127.0.0.1:0", func(ctx context.Context, msgID uint8, payload []byte) (uint8, []byte, error) {
		return msgID, payload, nil
	})
	if err != nil {
		t.Fatalf("Listen: %v", err)
	}
	defer func() { _ = srv.Close() }()

	cli := New(Config{
		ControlStreamsPerNode: 4,
		BulkStreamsPerNode:    2,
	})
	defer func() { _ = cli.Close() }()

	var (
		drainedSent atomic.Int64
		drainedRecv atomic.Int64
		drainedOK   atomic.Int64
		obsWG       sync.WaitGroup
	)
	stop := make(chan struct{})
	for range 2 {
		obsWG.Add(1)
		go func() {
			defer obsWG.Done()
			for {
				select {
				case <-stop:
					return
				default:
					_ = cli.MetricsSnapshot()
					_ = srv.MetricsSnapshot()
					_ = cli.Stats()
					d := cli.DrainMetricDeltas()
					drainedSent.Add(d.SentBytes)
					drainedRecv.Add(d.ReceivedBytes)
					drainedOK.Add(d.DialsOK)
				}
			}
		}()
	}

	var workWG sync.WaitGroup
	ctrlPayload := makePattern(256, 7)
	bulkPayload := makePattern(64<<10, 9)
	for g := range 8 {
		workWG.Add(1)
		go func(id int) {
			defer workWG.Done()
			for i := range 25 {
				if (id+i)%5 == 0 {
					if _, _, err := cli.CallBulk(context.Background(), addr, 101, bulkPayload); err != nil {
						t.Errorf("CallBulk: %v", err)
						return
					}
				} else {
					if _, _, err := cli.Call(context.Background(), addr, 100, ctrlPayload); err != nil {
						t.Errorf("Call: %v", err)
						return
					}
				}
			}
		}(g)
	}

	workWG.Wait()
	close(stop)
	obsWG.Wait()

	rem := cli.DrainMetricDeltas()
	totalSent := drainedSent.Load() + rem.SentBytes
	totalRecv := drainedRecv.Load() + rem.ReceivedBytes
	totalOK := drainedOK.Load() + rem.DialsOK

	snap := cli.MetricsSnapshot()
	if totalSent != snap.SentBytes {
		t.Fatalf("sum of drained SentBytes (%d) != cumulative (%d)", totalSent, snap.SentBytes)
	}
	if totalRecv != snap.ReceivedBytes {
		t.Fatalf("sum of drained ReceivedBytes (%d) != cumulative (%d)", totalRecv, snap.ReceivedBytes)
	}
	if totalOK != snap.DialsOK {
		t.Fatalf("sum of drained DialsOK (%d) != cumulative (%d)", totalOK, snap.DialsOK)
	}
	if snap.Connections != 6 {
		t.Fatalf("expected 6 active connections (4 ctrl + 2 bulk), got %d", snap.Connections)
	}
}

func TestTransportMetricsOverloaded(t *testing.T) {
	const (
		normalMsgID  = uint8(50)
		pendingCount = 256
		rejectCount  = 12
	)

	activeEntered := make(chan struct{}, 1)
	releaseActive := make(chan struct{})

	srv := New(Config{MaxConcurrentHandlers: 1})
	addr, err := srv.Listen("127.0.0.1:0", func(ctx context.Context, msgID uint8, payload []byte) (uint8, []byte, error) {
		if string(payload) == "block" {
			activeEntered <- struct{}{}
			select {
			case <-releaseActive:
				return msgID, payload, nil
			case <-ctx.Done():
				return 0, nil, ctx.Err()
			}
		}
		return msgID, payload, nil
	})
	if err != nil {
		t.Fatalf("Listen: %v", err)
	}
	defer func() { _ = srv.Close() }()

	cli := New(Config{ControlStreamsPerNode: 1})
	defer func() { _ = cli.Close() }()

	if _, _, err := cli.Call(context.Background(), addr, normalMsgID, []byte("warm")); err != nil {
		t.Fatalf("warmup Call: %v", err)
	}

	activeDone := make(chan error, 1)
	go func() {
		_, _, err := cli.Call(context.Background(), addr, normalMsgID, []byte("block"))
		activeDone <- err
	}()
	select {
	case <-activeEntered:
	case <-time.After(3 * time.Second):
		t.Fatal("active blocker never entered")
	}

	pendingCtx, cancelPending := context.WithCancel(context.Background())
	defer cancelPending()
	var pendingWG sync.WaitGroup
	for range pendingCount {
		pendingWG.Add(1)
		go func() {
			defer pendingWG.Done()
			_, _, _ = cli.Call(pendingCtx, addr, normalMsgID, []byte("p"))
		}()
	}
	waitForPendingCount(t, srv, pendingCount)

	// Baseline snapshot and drain must start at 0 overloaded.
	if got := srv.MetricsSnapshot().Overloaded; got != 0 {
		t.Fatalf("initial Overloaded = %d, want 0", got)
	}
	_ = srv.DrainMetricDeltas()

	for i := range rejectCount {
		_, _, err := cli.Call(context.Background(), addr, normalMsgID, []byte("overflow"))
		if !errors.Is(err, ErrOverloaded) {
			t.Fatalf("overflow call %d err = %v, want ErrOverloaded", i, err)
		}
	}

	snap := srv.MetricsSnapshot()
	if snap.Overloaded != rejectCount {
		t.Fatalf("MetricsSnapshot().Overloaded = %d, want %d", snap.Overloaded, rejectCount)
	}

	// Verify JSON serialization uses the "overloaded" field name.
	raw, err := json.Marshal(snap)
	if err != nil {
		t.Fatalf("json.Marshal(TransportMetricsSnapshot): %v", err)
	}
	var decoded map[string]any
	if err := json.Unmarshal(raw, &decoded); err != nil {
		t.Fatalf("json.Unmarshal: %v", err)
	}
	if v, ok := decoded["overloaded"].(float64); !ok || int64(v) != rejectCount {
		t.Fatalf("json overloaded = %v (ok=%v), want %d", decoded["overloaded"], ok, rejectCount)
	}

	d1 := srv.DrainMetricDeltas()
	if d1.Overloaded != rejectCount {
		t.Fatalf("first DrainMetricDeltas().Overloaded = %d, want %d", d1.Overloaded, rejectCount)
	}
	d2 := srv.DrainMetricDeltas()
	if d2.Overloaded != 0 {
		t.Fatalf("second DrainMetricDeltas().Overloaded = %d, want 0", d2.Overloaded)
	}
	// Draining deltas must not mutate cumulative MetricsSnapshot.
	if after := srv.MetricsSnapshot().Overloaded; after != rejectCount {
		t.Fatalf("MetricsSnapshot().Overloaded after drain = %d, want %d", after, rejectCount)
	}

	close(releaseActive)
	cancelPending()
	pendingWG.Wait()
	if err := <-activeDone; err != nil {
		t.Fatalf("active blocker err = %v, want nil", err)
	}
}
