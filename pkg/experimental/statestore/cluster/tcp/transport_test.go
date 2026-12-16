package tcp

import (
	"bytes"
	"context"
	"crypto/ecdsa"
	"crypto/elliptic"
	cryptorand "crypto/rand"
	"crypto/x509"
	"crypto/x509/pkix"
	"encoding/binary"
	"encoding/pem"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"math/big"
	"net"
	"runtime"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/inngest/inngest/pkg/logger"
)

func startEchoServer(t *testing.T, cfg Config, handler Handler) (*Transport, string) {
	t.Helper()
	srv := New(cfg)
	addr, err := srv.Listen("127.0.0.1:0", handler)
	if err != nil {
		t.Fatalf("Listen failed: %v", err)
	}
	t.Cleanup(func() {
		_ = srv.Close()
	})
	return srv, addr
}

func makePattern(size int, seed byte) []byte {
	b := make([]byte, size)
	for i := range b {
		b[i] = byte((i*31 + int(seed)) & 0xff)
	}
	return b
}

func TestControlRoundTripAndOutOfOrder(t *testing.T) {
	slowStarted := make(chan struct{})
	releaseSlow := make(chan struct{})

	_, addr := startEchoServer(t, Config{}, func(ctx context.Context, msgID uint8, payload []byte) (uint8, []byte, error) {
		switch msgID {
		case 1:
			// Slow request that blocks until released.
			close(slowStarted)
			select {
			case <-releaseSlow:
				return 101, append([]byte("slow:"), payload...), nil
			case <-ctx.Done():
				return 0, nil, ctx.Err()
			}
		case 2:
			return 102, append([]byte("fast:"), payload...), nil
		case 3:
			return 0, nil, errors.New("handler boom")
		case 4:
			return 104, nil, nil
		default:
			return msgID, payload, nil
		}
	})

	// Force a single control stream so all requests share one TCP socket.
	cli := New(Config{ControlStreamsPerNode: 1})
	defer func() { _ = cli.Close() }()

	ctx := context.Background()

	// Empty payload round-trip.
	respID, resp, err := cli.Call(ctx, addr, 4, nil)
	if err != nil {
		t.Fatalf("empty Call failed: %v", err)
	}
	if respID != 104 || len(resp) != 0 {
		t.Fatalf("unexpected empty response: id=%d len=%d", respID, len(resp))
	}

	// Remote handler error round-trip.
	_, _, err = cli.Call(ctx, addr, 3, []byte("bad"))
	var remErr *RemoteError
	if !errors.As(err, &remErr) || remErr.Error() != "handler boom" {
		t.Fatalf("expected RemoteError('handler boom'), got %T: %v", err, err)
	}

	// Launch one slow request on the single control stream.
	slowDone := make(chan error, 1)
	go func() {
		id, body, callErr := cli.Call(ctx, addr, 1, []byte("req-slow"))
		if callErr != nil {
			slowDone <- callErr
			return
		}
		if id != 101 || string(body) != "slow:req-slow" {
			slowDone <- fmt.Errorf("unexpected slow reply: id=%d body=%q", id, body)
			return
		}
		slowDone <- nil
	}()

	select {
	case <-slowStarted:
	case <-time.After(3 * time.Second):
		t.Fatal("slow handler never started")
	}

	// Fire 20 fast requests on the exact same TCP stream while slow is blocked.
	var wg sync.WaitGroup
	errCh := make(chan error, 20)
	for i := 0; i < 20; i++ {
		wg.Add(1)
		go func(n int) {
			defer wg.Done()
			req := fmt.Sprintf("fast-%d", n)
			id, body, callErr := cli.Call(ctx, addr, 2, []byte(req))
			if callErr != nil {
				errCh <- callErr
				return
			}
			want := "fast:" + req
			if id != 102 || string(body) != want {
				errCh <- fmt.Errorf("got id=%d body=%q want id=102 body=%q", id, body, want)
			}
		}(i)
	}
	wg.Wait()
	close(errCh)
	for callErr := range errCh {
		t.Fatalf("fast out-of-order call failed: %v", callErr)
	}

	// Slow request must still be waiting until we release it.
	select {
	case err := <-slowDone:
		t.Fatalf("slow request finished prematurely: %v", err)
	default:
	}

	close(releaseSlow)
	select {
	case err := <-slowDone:
		if err != nil {
			t.Fatalf("slow request failed: %v", err)
		}
	case <-time.After(3 * time.Second):
		t.Fatal("slow request did not complete after release")
	}

	st := cli.Stats()
	if st.ControlRequests != 23 || st.BulkRequests != 0 {
		t.Fatalf("unexpected stats: %+v", st)
	}
}

func TestDualLaneIsolationUnder16MBBulkFlood(t *testing.T) {
	const (
		bulkSize     = 16 << 20 // 16 MiB (> 4 MiB BulkChunkThreshold)
		bulkWorkers  = 4
		controlCalls = 400
	)

	bulkResp := makePattern(bulkSize, 77)
	srv, addr := startEchoServer(t, Config{}, func(ctx context.Context, msgID uint8, payload []byte) (uint8, []byte, error) {
		switch msgID {
		case 10:
			// Control ping
			return 10, payload, nil
		case 20:
			// Bulk echo: verify length and return 16 MiB chunked response
			if len(payload) != bulkSize {
				return 0, nil, fmt.Errorf("unexpected bulk size %d", len(payload))
			}
			return 20, payload, nil
		case 21:
			// Small request over CallBulk returning 16 MiB response (e.g. LoadState)
			return 21, bulkResp, nil
		default:
			return msgID, payload, nil
		}
	})

	cli := New(Config{
		ControlStreamsPerNode: 4,
		BulkStreamsPerNode:    4,
	})
	defer func() { _ = cli.Close() }()

	ctx := context.Background()

	// Warm up both control and bulk stream pools so handshake time is excluded
	// from latency measurements.
	for i := 0; i < 8; i++ {
		if _, _, err := cli.Call(ctx, addr, 10, []byte("warm")); err != nil {
			t.Fatalf("control warmup failed: %v", err)
		}
	}
	for i := 0; i < 4; i++ {
		id, got, err := cli.CallBulk(ctx, addr, 21, []byte("load-state"))
		if err != nil {
			t.Fatalf("bulk warmup failed: %v", err)
		}
		if id != 21 || !bytes.Equal(got, bulkResp) {
			t.Fatalf("bulk warmup response mismatch: id=%d len=%d", id, len(got))
		}
	}

	// Verify automatic routing of > MaxSmallFrameBytes payload to Bulk lane via Call().
	mediumBulk := makePattern(MaxSmallFrameBytes+1024, 33)
	beforeStats := cli.Stats()
	_, gotMedium, err := cli.Call(ctx, addr, 99, mediumBulk)
	if err != nil {
		t.Fatalf("auto-routed bulk Call failed: %v", err)
	}
	if !bytes.Equal(gotMedium, mediumBulk) {
		t.Fatal("auto-routed bulk payload mismatch")
	}
	afterStats := cli.Stats()
	if afterStats.BulkRequests != beforeStats.BulkRequests+1 || afterStats.ControlRequests != beforeStats.ControlRequests {
		t.Fatalf("expected auto-route to bulk: before=%+v after=%+v", beforeStats, afterStats)
	}

	// Flood the Bulk lane with concurrent 16 MiB bidirectional chunked transfers.
	stopBulk := make(chan struct{})
	var bulkCompleted atomic.Int64
	var bulkErr atomic.Pointer[error]
	var bulkWG sync.WaitGroup

	payloads := make([][]byte, bulkWorkers)
	for w := 0; w < bulkWorkers; w++ {
		payloads[w] = makePattern(bulkSize, byte(w+1))
	}

	bulkActive := make(chan struct{}, bulkWorkers)
	for w := 0; w < bulkWorkers; w++ {
		bulkWG.Add(1)
		go func(worker int) {
			defer bulkWG.Done()
			p := payloads[worker]
			signaled := false
			for {
				select {
				case <-stopBulk:
					return
				default:
				}
				if !signaled {
					bulkActive <- struct{}{}
					signaled = true
				}
				id, resp, callErr := cli.CallBulk(ctx, addr, 20, p)
				if callErr != nil {
					bulkErr.CompareAndSwap(nil, &callErr)
					return
				}
				if id != 20 || len(resp) != len(p) || resp[0] != p[0] || resp[len(resp)-1] != p[len(p)-1] || resp[bulkSize/2] != p[bulkSize/2] {
					mismatchErr := fmt.Errorf("worker %d bulk echo corruption: id=%d len=%d", worker, id, len(resp))
					bulkErr.CompareAndSwap(nil, &mismatchErr)
					return
				}
				bulkCompleted.Add(1)
			}
		}(w)
	}

	for w := 0; w < bulkWorkers; w++ {
		<-bulkActive
	}

	// Run control RPCs while 16 MiB bulk transfers saturate the bulk lane.
	ctrlReq := makePattern(128, 9)
	latencies := make([]time.Duration, controlCalls)
	for i := 0; i < controlCalls; i++ {
		start := time.Now()
		id, resp, callErr := cli.Call(ctx, addr, 10, ctrlReq)
		latencies[i] = time.Since(start)
		if callErr != nil {
			t.Fatalf("control call %d failed during bulk flood: %v", i, callErr)
		}
		if id != 10 || !bytes.Equal(resp, ctrlReq) {
			t.Fatalf("control call %d response mismatch", i)
		}
	}

	// Ensure at least one full round of bulk 16 MiB transfers finished during the flood.
	deadline := time.Now().Add(15 * time.Second)
	for bulkCompleted.Load() < bulkWorkers && time.Now().Before(deadline) {
		time.Sleep(10 * time.Millisecond)
	}
	close(stopBulk)
	bulkWG.Wait()

	if errPtr := bulkErr.Load(); errPtr != nil {
		t.Fatalf("bulk flood worker failed: %v", *errPtr)
	}
	if bulkCompleted.Load() < bulkWorkers {
		t.Fatalf("expected at least %d completed 16 MiB transfers, got %d", bulkWorkers, bulkCompleted.Load())
	}

	slices.Sort(latencies)
	p50 := latencies[len(latencies)/2]
	p99 := latencies[(len(latencies)*99)/100]
	t.Logf("Control lane during %d-worker 16 MiB bulk flood (%d transfers): p50=%v p99=%v",
		bulkWorkers, bulkCompleted.Load(), p50, p99)

	// Under a healthy loopback environment, dual-lane isolation keeps control p99
	// well below a few milliseconds (sub-millisecond without -race).
	maxP99 := 5 * time.Millisecond
	if p99 > maxP99 {
		t.Fatalf("control p99 latency too high under bulk flood: p99=%v (limit=%v)", p99, maxP99)
	}

	cliStats := cli.Stats()
	srvStats := srv.Stats()
	if cliStats.ChunksSent == 0 || cliStats.ChunksRecv == 0 {
		t.Fatalf("expected multi-chunk counters > 0 on client: %+v", cliStats)
	}
	if srvStats.ChunksSent == 0 || srvStats.ChunksRecv == 0 {
		t.Fatalf("expected multi-chunk counters > 0 on server: %+v", srvStats)
	}
}

func TestFrameSizeLimits(t *testing.T) {
	srv, addr := startEchoServer(t, Config{
		MaxSmallFrameBytes: MaxSmallFrameBytes,
		MaxBulkFrameBytes:  MaxBulkFrameBytes,
	}, func(ctx context.Context, msgID uint8, payload []byte) (uint8, []byte, error) {
		if msgID == 50 {
			// Return an oversized response for the control lane.
			return 50, make([]byte, MaxSmallFrameBytes+1), nil
		}
		return msgID, payload, nil
	})

	cli := New(Config{
		MaxSmallFrameBytes: MaxSmallFrameBytes,
		MaxBulkFrameBytes:  MaxBulkFrameBytes,
	})
	defer func() { _ = cli.Close() }()

	ctx := context.Background()

	// 1. Client rejects > 40 MiB on both Call and CallBulk with ErrFrameTooLarge.
	oversizedBulk := make([]byte, MaxBulkFrameBytes+1)
	if _, _, err := cli.Call(ctx, addr, 1, oversizedBulk); !errors.Is(err, ErrFrameTooLarge) {
		t.Fatalf("expected ErrFrameTooLarge from Call(>40MiB), got %v", err)
	}
	if _, _, err := cli.CallBulk(ctx, addr, 1, oversizedBulk); !errors.Is(err, ErrFrameTooLarge) {
		t.Fatalf("expected ErrFrameTooLarge from CallBulk(>40MiB), got %v", err)
	}

	// 2. Server handler returning > MaxSmallFrameBytes on control stream returns
	// ErrFrameTooLarge and keeps the control stream healthy.
	if _, _, err := cli.Call(ctx, addr, 50, []byte("small-req")); !errors.Is(err, ErrFrameTooLarge) {
		t.Fatalf("expected ErrFrameTooLarge for oversized control response, got %v", err)
	}
	if _, resp, err := cli.Call(ctx, addr, 1, []byte("still-ok")); err != nil || string(resp) != "still-ok" {
		t.Fatalf("control stream should remain healthy after oversized handler response: err=%v resp=%q", err, resp)
	}

	// 3. Raw peer sending > MaxSmallFrameBytes header on control lane is rejected
	// and disconnected immediately by the server.
	rawCtrl, err := net.DialTimeout("tcp", addr, 2*time.Second)
	if err != nil {
		t.Fatalf("raw dial failed: %v", err)
	}
	defer func() { _ = rawCtrl.Close() }()
	if _, err := clientHandshake(ctx, rawCtrl, laneControl, "", MinProtocolVersion, MaxProtocolVersion, DefaultCapabilities, 2*time.Second); err != nil {
		t.Fatalf("raw control handshake failed: %v", err)
	}
	var hdr [frameHeaderSize]byte
	encodeFrameHeader(hdr[:], MaxSmallFrameBytes+1, 1, 1, 0)
	if _, err := rawCtrl.Write(hdr[:]); err != nil {
		t.Fatalf("write oversized control header failed: %v", err)
	}
	_ = rawCtrl.SetReadDeadline(time.Now().Add(2 * time.Second))
	one := make([]byte, 1)
	if _, err := rawCtrl.Read(one); err == nil {
		t.Fatal("expected server to close control connection after oversized frame header")
	}

	// 4. Raw peer sending > MaxBulkFrameBytes header on bulk lane is rejected
	// immediately without allocating.
	rawBulk, err := net.DialTimeout("tcp", addr, 2*time.Second)
	if err != nil {
		t.Fatalf("raw bulk dial failed: %v", err)
	}
	defer func() { _ = rawBulk.Close() }()
	if _, err := clientHandshake(ctx, rawBulk, laneBulk, "", MinProtocolVersion, MaxProtocolVersion, DefaultCapabilities, 2*time.Second); err != nil {
		t.Fatalf("raw bulk handshake failed: %v", err)
	}
	encodeFrameHeader(hdr[:], MaxBulkFrameBytes+1, 1, 1, 0)
	if _, err := rawBulk.Write(hdr[:]); err != nil {
		t.Fatalf("write oversized bulk header failed: %v", err)
	}
	_ = rawBulk.SetReadDeadline(time.Now().Add(2 * time.Second))
	if _, err := rawBulk.Read(one); err == nil {
		t.Fatal("expected server to close bulk connection after oversized single frame header")
	}

	// 5. Raw peer sending chunked frame with totalSize hint > MaxBulkFrameBytes
	// is rejected immediately without allocating.
	rawChunk, err := net.DialTimeout("tcp", addr, 2*time.Second)
	if err != nil {
		t.Fatalf("raw chunk dial failed: %v", err)
	}
	defer func() { _ = rawChunk.Close() }()
	if _, err := clientHandshake(ctx, rawChunk, laneBulk, "", MinProtocolVersion, MaxProtocolVersion, DefaultCapabilities, 2*time.Second); err != nil {
		t.Fatalf("raw chunk handshake failed: %v", err)
	}
	chunkFrame := make([]byte, frameHeaderSize+chunkHintSize+8)
	encodeFrameHeader(chunkFrame, chunkHintSize+8, 1, 1, flagChunk)
	binary.BigEndian.PutUint32(chunkFrame[frameHeaderSize:frameHeaderSize+chunkHintSize], uint32(MaxBulkFrameBytes+1))
	if _, err := rawChunk.Write(chunkFrame); err != nil {
		t.Fatalf("write oversized chunk hint failed: %v", err)
	}
	_ = rawChunk.SetReadDeadline(time.Now().Add(2 * time.Second))
	if _, err := rawChunk.Read(one); err == nil {
		t.Fatal("expected server to close bulk connection after oversized chunk totalSize hint")
	}

	if srv.Stats().Errors < 3 {
		t.Fatalf("expected server error count >= 3, got %d", srv.Stats().Errors)
	}
}

func generateTestPKI(t *testing.T, dnsNames ...string) (caPEM, certPEM, keyPEM []byte) {
	t.Helper()
	caKey, err := ecdsa.GenerateKey(elliptic.P256(), cryptorand.Reader)
	if err != nil {
		t.Fatalf("generate CA key: %v", err)
	}
	caTmpl := &x509.Certificate{
		SerialNumber:          big.NewInt(1),
		Subject:               pkix.Name{CommonName: "test-ca"},
		NotBefore:             time.Now().Add(-time.Hour),
		NotAfter:              time.Now().Add(time.Hour),
		KeyUsage:              x509.KeyUsageCertSign | x509.KeyUsageCRLSign,
		BasicConstraintsValid: true,
		IsCA:                  true,
	}
	caDER, err := x509.CreateCertificate(cryptorand.Reader, caTmpl, caTmpl, &caKey.PublicKey, caKey)
	if err != nil {
		t.Fatalf("create CA cert: %v", err)
	}
	caCert, err := x509.ParseCertificate(caDER)
	if err != nil {
		t.Fatalf("parse CA cert: %v", err)
	}

	leafKey, err := ecdsa.GenerateKey(elliptic.P256(), cryptorand.Reader)
	if err != nil {
		t.Fatalf("generate leaf key: %v", err)
	}
	leafTmpl := &x509.Certificate{
		SerialNumber: big.NewInt(2),
		Subject:      pkix.Name{CommonName: dnsNames[0]},
		DNSNames:     dnsNames,
		NotBefore:    time.Now().Add(-time.Hour),
		NotAfter:     time.Now().Add(time.Hour),
		KeyUsage:     x509.KeyUsageDigitalSignature,
		ExtKeyUsage:  []x509.ExtKeyUsage{x509.ExtKeyUsageServerAuth, x509.ExtKeyUsageClientAuth},
	}
	leafDER, err := x509.CreateCertificate(cryptorand.Reader, leafTmpl, caCert, &leafKey.PublicKey, caKey)
	if err != nil {
		t.Fatalf("create leaf cert: %v", err)
	}
	leafKeyDER, err := x509.MarshalECPrivateKey(leafKey)
	if err != nil {
		t.Fatalf("marshal leaf key: %v", err)
	}

	caPEM = pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: caDER})
	certPEM = pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: leafDER})
	keyPEM = pem.EncodeToMemory(&pem.Block{Type: "EC PRIVATE KEY", Bytes: leafKeyDER})
	return caPEM, certPEM, keyPEM
}

func TestAuthTokenAndTLS(t *testing.T) {
	ctx := context.Background()
	echo := func(ctx context.Context, msgID uint8, payload []byte) (uint8, []byte, error) {
		return msgID, payload, nil
	}

	t.Run("auth token match and mismatch", func(t *testing.T) {
		_, addr := startEchoServer(t, Config{AuthToken: "super-secret-token"}, echo)

		okCli := New(Config{AuthToken: "super-secret-token"})
		defer func() { _ = okCli.Close() }()
		_, resp, err := okCli.Call(ctx, addr, 7, []byte("hello-auth"))
		if err != nil || string(resp) != "hello-auth" {
			t.Fatalf("matching token failed: err=%v resp=%q", err, resp)
		}

		badCli := New(Config{AuthToken: "wrong-token"})
		defer func() { _ = badCli.Close() }()
		if _, _, err := badCli.Call(ctx, addr, 7, []byte("nope")); !errors.Is(err, ErrAuthFailed) {
			t.Fatalf("expected ErrAuthFailed for wrong token, got %v", err)
		}

		noTokenCli := New(Config{})
		defer func() { _ = noTokenCli.Close() }()
		if _, _, err := noTokenCli.Call(ctx, addr, 7, []byte("nope")); !errors.Is(err, ErrAuthFailed) {
			t.Fatalf("expected ErrAuthFailed for missing token, got %v", err)
		}
	})

	t.Run("TLS 1.3 and combined TLS+Auth", func(t *testing.T) {
		caPEM, certPEM, keyPEM := generateTestPKI(t, "statestore-cluster")
		otherCAPEM, _, _ := generateTestPKI(t, "statestore-cluster")

		serverTLS, clientTLS, err := PeerTLSFromPEM(certPEM, keyPEM, caPEM, "statestore-cluster")
		if err != nil {
			t.Fatalf("PeerTLSFromPEM: %v", err)
		}

		_, addr := startEchoServer(t, Config{
			TLSConfig: serverTLS,
			AuthToken: "tls-shared-secret",
		}, echo)

		okCli := New(Config{
			TLSConfig: clientTLS,
			AuthToken: "tls-shared-secret",
		})
		defer func() { _ = okCli.Close() }()

		// Small control RPC over TLS + auth.
		_, resp, err := okCli.Call(ctx, addr, 1, []byte("secure-ctrl"))
		if err != nil || string(resp) != "secure-ctrl" {
			t.Fatalf("TLS+auth control Call failed: err=%v resp=%q", err, resp)
		}

		// Chunked 6 MiB bulk RPC over TLS + auth.
		big := makePattern(6<<20, 42)
		_, respBig, err := okCli.CallBulk(ctx, addr, 2, big)
		if err != nil || !bytes.Equal(respBig, big) {
			t.Fatalf("TLS+auth bulk CallBulk failed: err=%v len=%d", err, len(respBig))
		}

		// Wrong auth token over valid TLS must return ErrAuthFailed.
		badTokenCli := New(Config{
			TLSConfig: clientTLS,
			AuthToken: "wrong-tls-secret",
		})
		defer func() { _ = badTokenCli.Close() }()
		if _, _, err := badTokenCli.Call(ctx, addr, 1, []byte("x")); !errors.Is(err, ErrAuthFailed) {
			t.Fatalf("expected ErrAuthFailed with wrong token over TLS, got %v", err)
		}

		// Untrusted CA must fail TLS handshake.
		untrustedTLS, err := ClientTLSFromCA(otherCAPEM, "statestore-cluster")
		if err != nil {
			t.Fatalf("ClientTLSFromCA: %v", err)
		}
		untrustedCli := New(Config{
			TLSConfig: untrustedTLS,
			AuthToken: "tls-shared-secret",
		})
		defer func() { _ = untrustedCli.Close() }()
		if _, _, err := untrustedCli.Call(ctx, addr, 1, []byte("x")); err == nil {
			t.Fatal("expected TLS handshake failure for untrusted CA")
		}

		// Wrong ServerName must fail TLS handshake.
		wrongNameTLS, err := ClientTLSFromCA(caPEM, "other-cluster")
		if err != nil {
			t.Fatalf("ClientTLSFromCA wrong name: %v", err)
		}
		wrongNameCli := New(Config{
			TLSConfig: wrongNameTLS,
			AuthToken: "tls-shared-secret",
		})
		defer func() { _ = wrongNameCli.Close() }()
		if _, _, err := wrongNameCli.Call(ctx, addr, 1, []byte("x")); err == nil {
			t.Fatal("expected TLS handshake failure for wrong ServerName")
		}
	})
}

func TestServerDisconnectFailsInFlightAndReconnects(t *testing.T) {
	inHandler := make(chan struct{})
	srv1 := New(Config{})
	addr, err := srv1.Listen("127.0.0.1:0", func(ctx context.Context, msgID uint8, payload []byte) (uint8, []byte, error) {
		if msgID == 1 {
			return 1, payload, nil
		}
		close(inHandler)
		<-ctx.Done()
		return 0, nil, ctx.Err()
	})
	if err != nil {
		t.Fatalf("Listen srv1: %v", err)
	}

	cli := New(Config{
		ControlStreamsPerNode: 1,
		BulkStreamsPerNode:    1,
	})
	defer func() { _ = cli.Close() }()

	ctx := context.Background()
	if _, resp, err := cli.Call(ctx, addr, 1, []byte("ping")); err != nil || string(resp) != "ping" {
		t.Fatalf("initial ping failed: err=%v resp=%q", err, resp)
	}

	// Start an in-flight RPC that blocks on the server.
	inFlightErr := make(chan error, 1)
	go func() {
		_, _, callErr := cli.Call(ctx, addr, 2, []byte("hang"))
		inFlightErr <- callErr
	}()

	select {
	case <-inHandler:
	case <-time.After(3 * time.Second):
		t.Fatal("server never received in-flight request")
	}

	// Shut down srv1 abruptly while the request is in flight.
	if err := srv1.Close(); err != nil {
		t.Fatalf("srv1.Close: %v", err)
	}

	select {
	case err := <-inFlightErr:
		if !errors.Is(err, ErrStreamBroken) {
			t.Fatalf("expected ErrStreamBroken for in-flight RPC on disconnect, got %v", err)
		}
	case <-time.After(3 * time.Second):
		t.Fatal("in-flight RPC hung after server disconnect")
	}

	// Restart a new server on the exact same address.
	srv2 := New(Config{})
	if _, err := srv2.Listen(addr, func(ctx context.Context, msgID uint8, payload []byte) (uint8, []byte, error) {
		return msgID, append([]byte("reconnected:"), payload...), nil
	}); err != nil {
		t.Fatalf("Listen srv2 on %s: %v", addr, err)
	}
	defer func() { _ = srv2.Close() }()

	// Next Call must transparently re-dial and succeed.
	_, resp, err := cli.Call(ctx, addr, 1, []byte("after-restart"))
	if err != nil || string(resp) != "reconnected:after-restart" {
		t.Fatalf("auto-reconnect Call failed: err=%v resp=%q", err, resp)
	}
}

func TestContextCancellationNoLeakOrCorruption(t *testing.T) {
	releaseDelayed := make(chan struct{})
	var delayedEntered atomic.Int32

	_, addr := startEchoServer(t, Config{}, func(ctx context.Context, msgID uint8, payload []byte) (uint8, []byte, error) {
		if msgID == 1 {
			delayedEntered.Add(1)
			select {
			case <-releaseDelayed:
				return 1, payload, nil
			case <-ctx.Done():
				return 0, nil, ctx.Err()
			}
		}
		return msgID, payload, nil
	})

	cli := New(Config{
		ControlStreamsPerNode: 1,
		BulkStreamsPerNode:    1,
	})
	defer func() { _ = cli.Close() }()

	// Establish the single control stream.
	if _, _, err := cli.Call(context.Background(), addr, 2, []byte("init")); err != nil {
		t.Fatalf("init call failed: %v", err)
	}

	// Issue 10 requests whose contexts expire before the server replies.
	var wg sync.WaitGroup
	for i := 0; i < 10; i++ {
		wg.Add(1)
		go func(n int) {
			defer wg.Done()
			cctx, cancel := context.WithTimeout(context.Background(), 40*time.Millisecond)
			defer cancel()
			_, _, err := cli.Call(cctx, addr, 1, fmt.Appendf(nil, "cancel-%d", n))
			if !errors.Is(err, context.DeadlineExceeded) {
				t.Errorf("expected DeadlineExceeded, got %v", err)
			}
		}(i)
	}
	wg.Wait()

	// Release all delayed handlers so their orphaned responses arrive on the wire.
	close(releaseDelayed)
	time.Sleep(50 * time.Millisecond)

	// Verify the pending waiter map is completely empty (no leaks).
	cli.peersMu.RLock()
	pool := cli.peers[addr]
	cli.peersMu.RUnlock()
	cs := pool.control[0].stream.Load()
	if cs == nil {
		t.Fatal("expected control stream to remain open")
	}
	cs.pendingMu.Lock()
	leaked := len(cs.pending)
	cs.pendingMu.Unlock()
	if leaked != 0 {
		t.Fatalf("leaked %d pending entries after context cancellations", leaked)
	}

	// Stream framing must remain completely uncorrupted for subsequent RPCs.
	for i := 0; i < 50; i++ {
		want := fmt.Sprintf("post-cancel-%d", i)
		id, resp, err := cli.Call(context.Background(), addr, 2, []byte(want))
		if err != nil {
			t.Fatalf("post-cancel call %d failed: %v", i, err)
		}
		if id != 2 || string(resp) != want {
			t.Fatalf("post-cancel call %d corrupted: id=%d resp=%q want=%q", i, id, resp, want)
		}
	}

	// Also verify canceling a chunked 12 MiB bulk call cleans up and leaves bulk stream usable.
	big := makePattern(12<<20, 5)
	cctx, cancel := context.WithCancel(context.Background())
	cancel()
	if _, _, err := cli.CallBulk(cctx, addr, 2, big); !errors.Is(err, context.Canceled) {
		t.Fatalf("expected context.Canceled for pre-canceled CallBulk, got %v", err)
	}
	_, respBig, err := cli.CallBulk(context.Background(), addr, 2, big)
	if err != nil || !bytes.Equal(respBig, big) {
		t.Fatalf("bulk call after cancel failed: err=%v len=%d", err, len(respBig))
	}
}

func TestGracefulCloseZeroGoroutineLeaks(t *testing.T) {
	// Settle any transient runtime goroutines before taking baseline.
	runtime.GC()
	time.Sleep(30 * time.Millisecond)
	baseGoroutines := runtime.NumGoroutine()

	srv := New(Config{})
	addr, err := srv.Listen("127.0.0.1:0", func(ctx context.Context, msgID uint8, payload []byte) (uint8, []byte, error) {
		return msgID, payload, nil
	})
	if err != nil {
		t.Fatalf("Listen: %v", err)
	}

	cli := New(Config{
		ControlStreamsPerNode: 4,
		BulkStreamsPerNode:    4,
	})

	ctx := context.Background()
	for i := 0; i < 16; i++ {
		if _, _, err := cli.Call(ctx, addr, 1, []byte("ctrl")); err != nil {
			t.Fatalf("Call %d: %v", i, err)
		}
	}
	bulkPayload := makePattern(5<<20, 11)
	for i := 0; i < 4; i++ {
		if _, _, err := cli.CallBulk(ctx, addr, 2, bulkPayload); err != nil {
			t.Fatalf("CallBulk %d: %v", i, err)
		}
	}

	if cli.Stats().ActiveStreams != 8 {
		t.Fatalf("expected 8 active client streams (4 ctrl + 4 bulk), got %d", cli.Stats().ActiveStreams)
	}

	if err := cli.Close(); err != nil {
		t.Fatalf("cli.Close: %v", err)
	}
	if err := srv.Close(); err != nil {
		t.Fatalf("srv.Close: %v", err)
	}

	if cli.Stats().ActiveStreams != 0 {
		t.Fatalf("expected 0 active client streams after Close, got %d", cli.Stats().ActiveStreams)
	}
	if srv.Stats().ActiveStreams != 0 {
		t.Fatalf("expected 0 active server streams after Close, got %d", srv.Stats().ActiveStreams)
	}
	if _, _, err := cli.Call(ctx, addr, 1, []byte("after-close")); !errors.Is(err, ErrClosed) {
		t.Fatalf("expected ErrClosed after Close, got %v", err)
	}

	deadline := time.Now().Add(2 * time.Second)
	for time.Now().Before(deadline) {
		if runtime.NumGoroutine() <= baseGoroutines+2 {
			return
		}
		time.Sleep(10 * time.Millisecond)
	}
	t.Fatalf("goroutine leak detected: baseline=%d current=%d", baseGoroutines, runtime.NumGoroutine())
}

func TestMidChunkCancelUnderBackpressureTearsDownAndRedials(t *testing.T) {
	bulkBlocked := make(chan struct{})
	releaseBulk := make(chan struct{})

	srv, addr := startEchoServer(t, Config{
		MaxConcurrentBulkHandlers: 1,
		BulkChunkThreshold:        1 << 20,
		BulkChunkSize:             1 << 20,
	}, func(ctx context.Context, msgID uint8, payload []byte) (uint8, []byte, error) {
		if msgID == 1 {
			select {
			case <-bulkBlocked:
			default:
				close(bulkBlocked)
			}
			select {
			case <-releaseBulk:
				return 1, []byte("unblocked"), nil
			case <-ctx.Done():
				return 0, nil, ctx.Err()
			}
		}
		return msgID, payload, nil
	})

	// Proxy the first bulk connection so we can pause peer reads deterministically
	// and create genuine TCP + writeCh backpressure without relying on server
	// readLoop stalls; subsequent redialed connections forward transparently.
	proxyLn, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatalf("proxy net.Listen: %v", err)
	}
	var (
		proxyWG      sync.WaitGroup
		connCount    atomic.Int32
		pauseFirst   atomic.Bool
		unpauseFirst = make(chan struct{})
		unpauseOnce  sync.Once
	)
	unpause := func() {
		unpauseOnce.Do(func() { close(unpauseFirst) })
	}
	defer func() {
		unpause()
		_ = proxyLn.Close()
		proxyWG.Wait()
	}()

	proxyWG.Add(1)
	go func() {
		defer proxyWG.Done()
		for {
			cliConn, acceptErr := proxyLn.Accept()
			if acceptErr != nil {
				return
			}
			srvConn, dialErr := net.Dial("tcp", addr)
			if dialErr != nil {
				_ = cliConn.Close()
				return
			}
			isFirst := connCount.Add(1) == 1
			proxyWG.Add(2)
			go func() {
				defer proxyWG.Done()
				defer func() { _ = srvConn.Close() }()
				buf := make([]byte, 32<<10)
				for {
					if isFirst && pauseFirst.Load() {
						<-unpauseFirst
					}
					n, rerr := cliConn.Read(buf)
					if n > 0 {
						if _, werr := srvConn.Write(buf[:n]); werr != nil {
							return
						}
					}
					if rerr != nil {
						return
					}
				}
			}()
			go func() {
				defer proxyWG.Done()
				defer func() { _ = cliConn.Close() }()
				_, _ = io.Copy(cliConn, srvConn)
			}()
		}
	}()
	proxyAddr := proxyLn.Addr().String()

	cli := New(Config{
		BulkStreamsPerNode: 1,
		BulkChunkThreshold: 1 << 20,
		BulkChunkSize:      1 << 20,
		WriteTimeout:       120 * time.Millisecond,
	})
	defer func() { _ = cli.Close() }()

	// Establish the single bulk stream.
	if _, resp, err := cli.CallBulk(context.Background(), proxyAddr, 2, []byte("warm")); err != nil || string(resp) != "warm" {
		t.Fatalf("warmup CallBulk failed: err=%v resp=%q", err, resp)
	}

	cli.peersMu.RLock()
	pool := cli.peers[proxyAddr]
	cli.peersMu.RUnlock()
	cs1 := pool.bulk[0].stream.Load()
	if cs1 == nil {
		t.Fatal("expected live bulk clientStream after warmup")
	}

	// Start an in-flight request on the stream, then pause peer reads on the
	// proxy so TCP send buffers and client writeCh (cap 8) fill completely.
	blocker1Done := make(chan error, 1)
	go func() {
		_, _, err := cli.CallBulk(context.Background(), proxyAddr, 1, []byte("wait-1"))
		blocker1Done <- err
	}()
	select {
	case <-bulkBlocked:
	case <-time.After(3 * time.Second):
		t.Fatal("first bulk handler never started")
	}
	pauseFirst.Store(true)

	// Send a large 32 MiB chunked payload (32 chunks of 1 MiB) that overflows
	// loopback socket buffers and fills writeCh (cap 8), then cancel mid-send.
	largePayload := makePattern(32<<20, 17)
	cancelCtx, cancel := context.WithTimeout(context.Background(), 60*time.Millisecond)
	defer cancel()
	_, _, err = cli.CallBulk(cancelCtx, proxyAddr, 2, largePayload)
	if !errors.Is(err, context.DeadlineExceeded) {
		t.Fatalf("expected DeadlineExceeded on backpressured mid-chunk cancel, got %v", err)
	}

	// Because the proxy remains paused past WriteTimeout while chunks and the
	// cancel frame cannot flush to the socket, the stalled stream must tear down
	// so the peer sees EOF and releases all partial reassembly buffers.
	failDeadline := time.Now().Add(2 * time.Second)
	for !cs1.isFailed() && time.Now().Before(failDeadline) {
		time.Sleep(5 * time.Millisecond)
	}
	if !cs1.isFailed() {
		t.Fatal("expected stalled bulk clientStream to fail after WriteTimeout")
	}

	unpause()
	close(releaseBulk)
	if b1Err := <-blocker1Done; !errors.Is(b1Err, ErrStreamBroken) {
		t.Fatalf("expected blocker1 to fail with ErrStreamBroken after teardown, got %v", b1Err)
	}

	// Subsequent CallBulk must transparently redial a fresh clean stream and succeed.
	verifyPayload := makePattern(5<<20, 23)
	id, resp, err := cli.CallBulk(context.Background(), proxyAddr, 2, verifyPayload)
	if err != nil {
		t.Fatalf("CallBulk after backpressured stream teardown failed: %v", err)
	}
	if id != 2 || !bytes.Equal(resp, verifyPayload) {
		t.Fatalf("CallBulk response mismatch after redial: id=%d len=%d", id, len(resp))
	}

	cs2 := pool.bulk[0].stream.Load()
	if cs2 == nil || cs2 == cs1 || cs2.isFailed() {
		t.Fatalf("expected pool to redial a new healthy clientStream (cs1=%p cs2=%p)", cs1, cs2)
	}

	// Verify the server cleaned up the dead stream (only the newly redialed stream remains).
	deadline := time.Now().Add(2 * time.Second)
	for srv.Stats().ActiveStreams != 1 && time.Now().Before(deadline) {
		time.Sleep(10 * time.Millisecond)
	}
	if got := srv.Stats().ActiveStreams; got != 1 {
		t.Fatalf("expected 1 active server stream after teardown+redial, got %d", got)
	}
}

func TestChunkReassemblyHardeningAndReadTimeout(t *testing.T) {
	ctx := context.Background()
	readTimeout := 80 * time.Millisecond
	_, addr := startEchoServer(t, Config{
		ReadTimeout: readTimeout,
	}, func(ctx context.Context, msgID uint8, payload []byte) (uint8, []byte, error) {
		return msgID, payload, nil
	})

	dialBulk := func(t *testing.T) net.Conn {
		t.Helper()
		c, err := net.DialTimeout("tcp", addr, 2*time.Second)
		if err != nil {
			t.Fatalf("raw dial: %v", err)
		}
		t.Cleanup(func() { _ = c.Close() })
		if _, err := clientHandshake(ctx, c, laneBulk, "", MinProtocolVersion, MaxProtocolVersion, DefaultCapabilities, 2*time.Second); err != nil {
			t.Fatalf("raw handshake: %v", err)
		}
		return c
	}

	assertClosed := func(t *testing.T, c net.Conn, wait time.Duration, desc string) {
		t.Helper()
		_ = c.SetReadDeadline(time.Now().Add(wait))
		var one [1]byte
		if _, err := c.Read(one[:]); err == nil {
			t.Fatalf("expected server to close connection (%s)", desc)
		}
	}

	t.Run("reject rawTotal == 0", func(t *testing.T) {
		c := dialBulk(t)
		frame := make([]byte, frameHeaderSize+chunkHintSize+4)
		encodeFrameHeader(frame, chunkHintSize+4, 1, 1, flagChunk)
		binary.BigEndian.PutUint32(frame[frameHeaderSize:frameHeaderSize+chunkHintSize], 0)
		if _, err := c.Write(frame); err != nil {
			t.Fatalf("write: %v", err)
		}
		assertClosed(t, c, 2*time.Second, "rawTotal == 0")
	})

	t.Run("reject zero-length non-final first chunk", func(t *testing.T) {
		c := dialBulk(t)
		frame := make([]byte, frameHeaderSize+chunkHintSize)
		encodeFrameHeader(frame, chunkHintSize, 1, 1, flagChunk)
		binary.BigEndian.PutUint32(frame[frameHeaderSize:frameHeaderSize+chunkHintSize], 1024)
		if _, err := c.Write(frame); err != nil {
			t.Fatalf("write: %v", err)
		}
		assertClosed(t, c, 2*time.Second, "zero-length non-final first chunk")
	})

	t.Run("reject zero-length non-final continuation chunk", func(t *testing.T) {
		c := dialBulk(t)
		first := make([]byte, frameHeaderSize+chunkHintSize+16)
		encodeFrameHeader(first, chunkHintSize+16, 1, 1, flagChunk)
		binary.BigEndian.PutUint32(first[frameHeaderSize:frameHeaderSize+chunkHintSize], 1024)
		if _, err := c.Write(first); err != nil {
			t.Fatalf("write first: %v", err)
		}
		emptyCont := make([]byte, frameHeaderSize)
		encodeFrameHeader(emptyCont, 0, 1, 1, flagChunk)
		if _, err := c.Write(emptyCont); err != nil {
			t.Fatalf("write empty continuation: %v", err)
		}
		assertClosed(t, c, 2*time.Second, "zero-length non-final continuation chunk")
	})

	t.Run("reject exceeding maxActiveReassemblies", func(t *testing.T) {
		c := dialBulk(t)
		frame := make([]byte, frameHeaderSize+chunkHintSize+1)
		for i := uint64(1); i <= maxActiveReassemblies+1; i++ {
			encodeFrameHeader(frame, chunkHintSize+1, 1, i, flagChunk)
			binary.BigEndian.PutUint32(frame[frameHeaderSize:frameHeaderSize+chunkHintSize], 64)
			frame[frameHeaderSize+chunkHintSize] = byte(i)
			if _, err := c.Write(frame); err != nil {
				// Peer may already have closed on the (maxActiveReassemblies+1)th frame.
				if i <= maxActiveReassemblies {
					t.Fatalf("write partial chunk %d failed prematurely: %v", i, err)
				}
				break
			}
		}
		assertClosed(t, c, 2*time.Second, "exceeding maxActiveReassemblies")
	})

	t.Run("stalled partial reassembly hits readTimeout", func(t *testing.T) {
		c := dialBulk(t)
		first := make([]byte, frameHeaderSize+chunkHintSize+8)
		encodeFrameHeader(first, chunkHintSize+8, 1, 1, flagChunk)
		binary.BigEndian.PutUint32(first[frameHeaderSize:frameHeaderSize+chunkHintSize], 1024)
		if _, err := c.Write(first); err != nil {
			t.Fatalf("write partial chunk: %v", err)
		}
		start := time.Now()
		assertClosed(t, c, 1*time.Second, "stalled partial reassembly")
		if elapsed := time.Since(start); elapsed > 600*time.Millisecond {
			t.Fatalf("stalled partial reassembly took too long to time out: %v", elapsed)
		}
	})

	t.Run("stalled partial header hits readTimeout", func(t *testing.T) {
		c := dialBulk(t)
		if _, err := c.Write([]byte{0x00, 0x00, 0x00, 0x10}); err != nil {
			t.Fatalf("write partial header: %v", err)
		}
		start := time.Now()
		assertClosed(t, c, 1*time.Second, "stalled partial header")
		if elapsed := time.Since(start); elapsed > 600*time.Millisecond {
			t.Fatalf("stalled partial header took too long to time out: %v", elapsed)
		}
	})

	t.Run("idle pooled stream stays alive past readTimeout", func(t *testing.T) {
		cli := New(Config{
			ControlStreamsPerNode: 1,
			ReadTimeout:           readTimeout,
		})
		defer func() { _ = cli.Close() }()

		if _, resp, err := cli.Call(ctx, addr, 1, []byte("before-idle")); err != nil || string(resp) != "before-idle" {
			t.Fatalf("initial call failed: err=%v resp=%q", err, resp)
		}
		cli.peersMu.RLock()
		cs1 := cli.peers[addr].control[0].stream.Load()
		cli.peersMu.RUnlock()

		time.Sleep(readTimeout * 2)

		if _, resp, err := cli.Call(ctx, addr, 1, []byte("after-idle")); err != nil || string(resp) != "after-idle" {
			t.Fatalf("post-idle call failed: err=%v resp=%q", err, resp)
		}
		cli.peersMu.RLock()
		cs2 := cli.peers[addr].control[0].stream.Load()
		cli.peersMu.RUnlock()
		if cs1 == nil || cs2 != cs1 {
			t.Fatalf("expected idle pooled stream to stay open past readTimeout (cs1=%p cs2=%p)", cs1, cs2)
		}
	})
}

func TestSaturatedBulkHandlersDoNotStarveControl(t *testing.T) {
	const bulkLimit = 2
	releaseBulk := make(chan struct{})
	bulkEntered := make(chan struct{}, 8)
	var bulkActive atomic.Int32
	var maxBulkActive atomic.Int32

	_, addr := startEchoServer(t, Config{
		MaxConcurrentHandlers:     4,
		MaxConcurrentBulkHandlers: bulkLimit,
	}, func(ctx context.Context, msgID uint8, payload []byte) (uint8, []byte, error) {
		if msgID == 20 {
			cur := bulkActive.Add(1)
			for {
				prev := maxBulkActive.Load()
				if cur <= prev || maxBulkActive.CompareAndSwap(prev, cur) {
					break
				}
			}
			bulkEntered <- struct{}{}
			defer bulkActive.Add(-1)
			select {
			case <-releaseBulk:
				return 20, payload, nil
			case <-ctx.Done():
				return 0, nil, ctx.Err()
			}
		}
		return msgID, payload, nil
	})

	cli := New(Config{
		ControlStreamsPerNode: 2,
		BulkStreamsPerNode:    2,
	})
	defer func() { _ = cli.Close() }()

	// Launch 4 concurrent bulk RPCs against a server with MaxConcurrentBulkHandlers=2
	// so the bulk handler semaphore is 100% saturated with extra waiters queued behind it.
	var bulkWG sync.WaitGroup
	bulkErrs := make(chan error, 4)
	for i := 0; i < 4; i++ {
		bulkWG.Add(1)
		go func(n int) {
			defer bulkWG.Done()
			_, _, err := cli.CallBulk(context.Background(), addr, 20, fmt.Appendf(nil, "bulk-%d", n))
			if err != nil {
				bulkErrs <- err
			}
		}(i)
	}

	for i := 0; i < bulkLimit; i++ {
		select {
		case <-bulkEntered:
		case <-time.After(3 * time.Second):
			t.Fatal("bulk handlers did not saturate")
		}
	}
	// Let the remaining 2 bulk requests reach the server and block on bulkHandlerSem.
	time.Sleep(25 * time.Millisecond)

	// While bulkHandlerSem is completely full, control-lane RPCs must still complete
	// immediately with low latency.
	for i := 0; i < 50; i++ {
		req := fmt.Appendf(nil, "ctrl-%d", i)
		start := time.Now()
		cctx, cancel := context.WithTimeout(context.Background(), 200*time.Millisecond)
		id, resp, err := cli.Call(cctx, addr, 10, req)
		cancel()
		elapsed := time.Since(start)
		if err != nil {
			t.Fatalf("control call %d starved while bulk handlers saturated: %v", i, err)
		}
		if id != 10 || !bytes.Equal(resp, req) {
			t.Fatalf("control call %d mismatch: id=%d resp=%q", i, id, resp)
		}
		if elapsed > 50*time.Millisecond {
			t.Fatalf("control call %d latency too high while bulk saturated: %v", i, elapsed)
		}
	}

	if got := maxBulkActive.Load(); got > bulkLimit {
		t.Fatalf("bulk concurrency exceeded limit: got %d want <= %d", got, bulkLimit)
	}

	close(releaseBulk)
	bulkWG.Wait()
	close(bulkErrs)
	for err := range bulkErrs {
		t.Fatalf("bulk call failed after release: %v", err)
	}
}

func TestCloseDoesNotStallOnPreHandshakePeer(t *testing.T) {
	t.Run("plaintext", func(t *testing.T) {
		srv := New(Config{DialTimeout: 5 * time.Second})
		addr, err := srv.Listen("127.0.0.1:0", func(ctx context.Context, msgID uint8, payload []byte) (uint8, []byte, error) {
			return msgID, payload, nil
		})
		if err != nil {
			t.Fatalf("Listen: %v", err)
		}

		// Open silent raw TCP peers that never send handshake bytes.
		conns := make([]net.Conn, 3)
		for i := range conns {
			c, dialErr := net.DialTimeout("tcp", addr, 2*time.Second)
			if dialErr != nil {
				t.Fatalf("raw dial %d: %v", i, dialErr)
			}
			conns[i] = c
			defer func() { _ = c.Close() }()
		}

		deadline := time.Now().Add(2 * time.Second)
		for time.Now().Before(deadline) {
			srv.srvMu.Lock()
			n := len(srv.preHandshakeConns)
			srv.srvMu.Unlock()
			if n == len(conns) {
				break
			}
			time.Sleep(5 * time.Millisecond)
		}

		start := time.Now()
		if err := srv.Close(); err != nil {
			t.Fatalf("Close: %v", err)
		}
		if elapsed := time.Since(start); elapsed >= 200*time.Millisecond {
			t.Fatalf("Transport.Close() stalled on silent pre-handshake peers: %v", elapsed)
		}
	})

	t.Run("tls", func(t *testing.T) {
		caPEM, certPEM, keyPEM := generateTestPKI(t, "statestore-cluster")
		serverTLS, _, err := PeerTLSFromPEM(certPEM, keyPEM, caPEM, "statestore-cluster")
		if err != nil {
			t.Fatalf("PeerTLSFromPEM: %v", err)
		}

		srv := New(Config{
			TLSConfig:   serverTLS,
			DialTimeout: 5 * time.Second,
		})
		addr, err := srv.Listen("127.0.0.1:0", func(ctx context.Context, msgID uint8, payload []byte) (uint8, []byte, error) {
			return msgID, payload, nil
		})
		if err != nil {
			t.Fatalf("Listen: %v", err)
		}

		c, err := net.DialTimeout("tcp", addr, 2*time.Second)
		if err != nil {
			t.Fatalf("raw dial: %v", err)
		}
		defer func() { _ = c.Close() }()

		deadline := time.Now().Add(2 * time.Second)
		for time.Now().Before(deadline) {
			srv.srvMu.Lock()
			n := len(srv.preHandshakeConns)
			srv.srvMu.Unlock()
			if n == 1 {
				break
			}
			time.Sleep(5 * time.Millisecond)
		}

		start := time.Now()
		if err := srv.Close(); err != nil {
			t.Fatalf("Close: %v", err)
		}
		if elapsed := time.Since(start); elapsed >= 200*time.Millisecond {
			t.Fatalf("TLS Transport.Close() stalled on silent pre-handshake peer: %v", elapsed)
		}
	})
}

func TestAcquireStreamRespectsCallerContextAndHandshakeCancel(t *testing.T) {
	t.Run("waiting caller respects short ctx deadline during slow dial", func(t *testing.T) {
		// Listener accepts TCP connections and stalls before replying to the handshake.
		ln, err := net.Listen("tcp", "127.0.0.1:0")
		if err != nil {
			t.Fatalf("net.Listen: %v", err)
		}
		defer func() { _ = ln.Close() }()

		accepted := make(chan net.Conn, 4)
		go func() {
			for {
				c, acceptErr := ln.Accept()
				if acceptErr != nil {
					return
				}
				accepted <- c
			}
		}()

		cli := New(Config{
			ControlStreamsPerNode: 1,
			DialTimeout:           3 * time.Second,
		})
		defer func() { _ = cli.Close() }()

		// Goroutine 1 starts dialing the single slot and blocks in clientHandshake.
		leaderCtx, cancelLeader := context.WithTimeout(context.Background(), 2*time.Second)
		defer cancelLeader()
		leaderErr := make(chan error, 1)
		go func() {
			_, _, callErr := cli.Call(leaderCtx, ln.Addr().String(), 1, []byte("slow"))
			leaderErr <- callErr
		}()

		var stalledConn net.Conn
		select {
		case stalledConn = <-accepted:
			defer func() { _ = stalledConn.Close() }()
		case <-time.After(2 * time.Second):
			t.Fatal("leader never dialed listener")
		}

		// Goroutine 2 hits the exact same slot with a short 30ms deadline and
		// must fail promptly rather than waiting on Goroutine 1's 2s dial.
		shortCtx, cancelShort := context.WithTimeout(context.Background(), 30*time.Millisecond)
		defer cancelShort()
		start := time.Now()
		_, _, err = cli.Call(shortCtx, ln.Addr().String(), 1, []byte("fast-timeout"))
		elapsed := time.Since(start)
		if !errors.Is(err, context.DeadlineExceeded) {
			t.Fatalf("expected context.DeadlineExceeded, got %v", err)
		}
		if elapsed > 200*time.Millisecond {
			t.Fatalf("caller blocked too long waiting on slow dial: %v", elapsed)
		}

		// Cancel leader and ensure it exits promptly.
		cancelLeader()
		select {
		case err := <-leaderErr:
			if !errors.Is(err, context.Canceled) {
				t.Fatalf("expected leader context.Canceled, got %v", err)
			}
		case <-time.After(1 * time.Second):
			t.Fatal("leader dial did not abort on cancel")
		}
	})

	t.Run("clientHandshake AfterFunc cancel race never leaves expired deadline", func(t *testing.T) {
		for i := 0; i < 100; i++ {
			c1, c2 := net.Pipe()
			ctx, cancel := context.WithCancel(context.Background())

			srvDone := make(chan struct{})
			go func() {
				defer close(srvDone)
				var hdr [handshakeHeaderLen]byte
				if _, err := io.ReadFull(c2, hdr[:]); err != nil {
					return
				}
				var reply [handshakeAckReplyLen]byte
				reply[0] = handshakeAckOK
				reply[1] = DefaultProtocolVersion
				binary.BigEndian.PutUint64(reply[2:10], DefaultCapabilities)
				_, _ = c2.Write(reply[:])
				// If client keeps the socket after handshake, echo one byte to prove
				// no late AfterFunc re-armed an expired deadline on c1.
				var ping [1]byte
				if _, err := io.ReadFull(c2, ping[:]); err == nil {
					_, _ = c2.Write(ping[:])
				}
			}()

			// Concurrently cancel ctx around the time handshake completes.
			go cancel()

			_, err := clientHandshake(ctx, c1, laneControl, "", MinProtocolVersion, MaxProtocolVersion, DefaultCapabilities, time.Second)
			if err == nil {
				// Handshake succeeded before cancel was observed; socket deadline
				// MUST be cleared and stay cleared (never armed by a late AfterFunc).
				if _, werr := c1.Write([]byte{0x42}); werr != nil {
					_ = c1.Close()
					_ = c2.Close()
					<-srvDone
					t.Fatalf("iter %d: post-handshake write failed (stale deadline race): %v", i, werr)
				}
				var pong [1]byte
				if _, rerr := io.ReadFull(c1, pong[:]); rerr != nil || pong[0] != 0x42 {
					_ = c1.Close()
					_ = c2.Close()
					<-srvDone
					t.Fatalf("iter %d: post-handshake read failed: err=%v byte=%x", i, rerr, pong[0])
				}
			}
			_ = c1.Close()
			_ = c2.Close()
			<-srvDone
		}
	})
}

func TestSeparateServerAndClientMTLS(t *testing.T) {
	ctx := context.Background()
	echo := func(ctx context.Context, msgID uint8, payload []byte) (uint8, []byte, error) {
		return msgID, payload, nil
	}

	caPEM, certPEM, keyPEM := generateTestPKI(t, "statestore-cluster")
	untrustedCAPEM, untrustedCertPEM, untrustedKeyPEM := generateTestPKI(t, "statestore-cluster")

	serverTLS, clientTLS, err := PeerMTLSFromPEM(certPEM, keyPEM, caPEM, "statestore-cluster")
	if err != nil {
		t.Fatalf("PeerMTLSFromPEM: %v", err)
	}

	// Configure two peer-to-peer transports that each enforce mTLS on their
	// listener (ServerTLSConfig) and present a client certificate when dialing
	// peers (ClientTLSConfig).
	nodeA := New(Config{
		ServerTLSConfig: serverTLS,
		ClientTLSConfig: clientTLS,
		AuthToken:       "mtls-shared-secret",
	})
	defer func() { _ = nodeA.Close() }()
	addrA, err := nodeA.Listen("127.0.0.1:0", echo)
	if err != nil {
		t.Fatalf("nodeA Listen: %v", err)
	}

	nodeB := New(Config{
		ServerTLSConfig: serverTLS,
		ClientTLSConfig: clientTLS,
		AuthToken:       "mtls-shared-secret",
	})
	defer func() { _ = nodeB.Close() }()
	addrB, err := nodeB.Listen("127.0.0.1:0", echo)
	if err != nil {
		t.Fatalf("nodeB Listen: %v", err)
	}

	// Bidirectional control and bulk RPCs succeed with valid mTLS certs.
	if _, resp, err := nodeA.Call(ctx, addrB, 1, []byte("a-to-b")); err != nil || string(resp) != "a-to-b" {
		t.Fatalf("nodeA->nodeB Call failed: err=%v resp=%q", err, resp)
	}
	if _, resp, err := nodeB.Call(ctx, addrA, 1, []byte("b-to-a")); err != nil || string(resp) != "b-to-a" {
		t.Fatalf("nodeB->nodeA Call failed: err=%v resp=%q", err, resp)
	}
	big := makePattern(5<<20, 77)
	if _, resp, err := nodeA.CallBulk(ctx, addrB, 2, big); err != nil || !bytes.Equal(resp, big) {
		t.Fatalf("nodeA->nodeB CallBulk failed: err=%v len=%d", err, len(resp))
	}

	// Client trusting the server CA but presenting NO client certificate must
	// be rejected by ServerTLSConfig (RequireAndVerifyClientCert).
	noClientCertTLS, err := ClientTLSFromCA(caPEM, "statestore-cluster")
	if err != nil {
		t.Fatalf("ClientTLSFromCA: %v", err)
	}
	noCertCli := New(Config{
		ClientTLSConfig: noClientCertTLS,
		AuthToken:       "mtls-shared-secret",
	})
	defer func() { _ = noCertCli.Close() }()
	if _, _, err := noCertCli.Call(ctx, addrA, 1, []byte("unauthenticated")); err == nil {
		t.Fatal("expected mTLS server to reject client without client certificate")
	}

	// Client trusting the server CA but presenting a client certificate signed
	// by an untrusted CA must also be rejected.
	_, untrustedClientTLS, err := PeerMTLSFromPEM(untrustedCertPEM, untrustedKeyPEM, untrustedCAPEM, "statestore-cluster")
	if err != nil {
		t.Fatalf("PeerMTLSFromPEM untrusted: %v", err)
	}
	untrustedClientTLS.RootCAs = noClientCertTLS.RootCAs
	untrustedCli := New(Config{
		ClientTLSConfig: untrustedClientTLS,
		AuthToken:       "mtls-shared-secret",
	})
	defer func() { _ = untrustedCli.Close() }()
	if _, _, err := untrustedCli.Call(ctx, addrA, 1, []byte("wrong-client-ca")); err == nil {
		t.Fatal("expected mTLS server to reject client certificate signed by untrusted CA")
	}
}

func TestSaturatedClientHandlersDoNotStarveReplication(t *testing.T) {
	t.Run("control lane", func(t *testing.T) {
		const clientLimit = 4
		releaseClients := make(chan struct{})
		clientEntered := make(chan struct{}, 8)
		var clientActive atomic.Int32
		var maxClientActive atomic.Int32

		_, addr := startEchoServer(t, Config{
			MaxConcurrentHandlers: clientLimit,
		}, func(ctx context.Context, msgID uint8, payload []byte) (uint8, []byte, error) {
			if msgID == 33 {
				cur := clientActive.Add(1)
				for {
					prev := maxClientActive.Load()
					if cur <= prev || maxClientActive.CompareAndSwap(prev, cur) {
						break
					}
				}
				clientEntered <- struct{}{}
				defer clientActive.Add(-1)
				select {
				case <-releaseClients:
					return msgID, payload, nil
				case <-ctx.Done():
					return 0, nil, ctx.Err()
				}
			}
			return msgID, payload, nil
		})

		// Force a single control stream so client RPCs and replication/coordinator
		// RPCs share the exact same control TCP connection.
		cli := New(Config{ControlStreamsPerNode: 1})
		defer func() { _ = cli.Close() }()

		// Warm up the control stream so dial/handshake time is excluded from latency checks.
		if _, resp, err := cli.Call(context.Background(), addr, 1, []byte("warm")); err != nil || string(resp) != "warm" {
			t.Fatalf("control warmup failed: err=%v resp=%q", err, resp)
		}

		// Saturate all 4 controlHandlerSem slots with blocked client RPCs (msgID=33).
		var clientWG sync.WaitGroup
		clientErrs := make(chan error, clientLimit+2)
		for i := 0; i < clientLimit; i++ {
			clientWG.Add(1)
			go func(n int) {
				defer clientWG.Done()
				_, _, err := cli.Call(context.Background(), addr, 33, fmt.Appendf(nil, "client-%d", n))
				if err != nil {
					clientErrs <- err
				}
			}(i)
		}

		for i := 0; i < clientLimit; i++ {
			select {
			case <-clientEntered:
			case <-time.After(3 * time.Second):
				t.Fatal("client handlers did not saturate controlHandlerSem")
			}
		}

		// Add extra client waiters from a second transport so controlHandlerSem
		// is both 100% full and actively contended.
		overflowCli := New(Config{ControlStreamsPerNode: 1})
		defer func() { _ = overflowCli.Close() }()
		for i := 0; i < 2; i++ {
			clientWG.Add(1)
			go func(n int) {
				defer clientWG.Done()
				_, _, err := overflowCli.Call(context.Background(), addr, 33, fmt.Appendf(nil, "overflow-%d", n))
				if err != nil {
					clientErrs <- err
				}
			}(i)
		}
		time.Sleep(20 * time.Millisecond)

		// Issue concurrent replication (msgID=1, msgID=3) and coordinator (msgID=64)
		// RPCs on the same control lane while client handlers are 100% saturated.
		priorityMsgIDs := []uint8{1, 3, 64}
		const callsPerMsgID = 10
		var replWG sync.WaitGroup
		replErrs := make(chan error, len(priorityMsgIDs)*callsPerMsgID)

		for _, msgID := range priorityMsgIDs {
			for i := 0; i < callsPerMsgID; i++ {
				replWG.Add(1)
				go func(id uint8, seq int) {
					defer replWG.Done()
					req := fmt.Appendf(nil, "priority-%d-%d", id, seq)
					cctx, cancel := context.WithTimeout(context.Background(), 200*time.Millisecond)
					defer cancel()
					start := time.Now()
					respID, resp, err := cli.Call(cctx, addr, id, req)
					elapsed := time.Since(start)
					if err != nil {
						replErrs <- fmt.Errorf("msgID=%d seq=%d starved while client handlers saturated: %w", id, seq, err)
						return
					}
					if respID != id || !bytes.Equal(resp, req) {
						replErrs <- fmt.Errorf("msgID=%d seq=%d response mismatch: got id=%d resp=%q", id, seq, respID, resp)
						return
					}
					if elapsed >= 50*time.Millisecond {
						replErrs <- fmt.Errorf("msgID=%d seq=%d took %v (want <50ms)", id, seq, elapsed)
					}
				}(msgID, i)
			}
		}

		replWG.Wait()
		close(replErrs)
		for err := range replErrs {
			t.Fatal(err)
		}

		if got := maxClientActive.Load(); got != clientLimit {
			t.Fatalf("client handler concurrency mismatch: got %d want %d", got, clientLimit)
		}

		close(releaseClients)
		clientWG.Wait()
		close(clientErrs)
		for err := range clientErrs {
			t.Fatalf("client RPC failed after release: %v", err)
		}
	})

	t.Run("bulk lane", func(t *testing.T) {
		const bulkClientLimit = 2
		releaseBulkClients := make(chan struct{})
		bulkClientEntered := make(chan struct{}, 8)
		var bulkClientActive atomic.Int32
		var maxBulkClientActive atomic.Int32

		_, addr := startEchoServer(t, Config{
			MaxConcurrentHandlers:     4,
			MaxConcurrentBulkHandlers: bulkClientLimit,
		}, func(ctx context.Context, msgID uint8, payload []byte) (uint8, []byte, error) {
			if msgID == 40 || msgID == 48 {
				cur := bulkClientActive.Add(1)
				for {
					prev := maxBulkClientActive.Load()
					if cur <= prev || maxBulkClientActive.CompareAndSwap(prev, cur) {
						break
					}
				}
				bulkClientEntered <- struct{}{}
				defer bulkClientActive.Add(-1)
				select {
				case <-releaseBulkClients:
					return msgID, payload, nil
				case <-ctx.Done():
					return 0, nil, ctx.Err()
				}
			}
			return msgID, payload, nil
		})

		cli := New(Config{BulkStreamsPerNode: 1})
		defer func() { _ = cli.Close() }()

		// Warm up the bulk stream before timing priority bulk replication RPCs.
		if _, resp, err := cli.CallBulk(context.Background(), addr, 1, []byte("warm-bulk")); err != nil || string(resp) != "warm-bulk" {
			t.Fatalf("bulk warmup failed: err=%v resp=%q", err, resp)
		}

		var bulkWG sync.WaitGroup
		bulkErrs := make(chan error, bulkClientLimit+2)
		for i := 0; i < bulkClientLimit; i++ {
			bulkWG.Add(1)
			go func(n int) {
				defer bulkWG.Done()
				_, _, err := cli.CallBulk(context.Background(), addr, 40, fmt.Appendf(nil, "load-state-%d", n))
				if err != nil {
					bulkErrs <- err
				}
			}(i)
		}

		for i := 0; i < bulkClientLimit; i++ {
			select {
			case <-bulkClientEntered:
			case <-time.After(3 * time.Second):
				t.Fatal("client bulk handlers did not saturate bulkHandlerSem")
			}
		}

		overflowCli := New(Config{BulkStreamsPerNode: 1})
		defer func() { _ = overflowCli.Close() }()
		for i := 0; i < 2; i++ {
			bulkWG.Add(1)
			go func(n int) {
				defer bulkWG.Done()
				_, _, err := overflowCli.CallBulk(context.Background(), addr, 48, fmt.Appendf(nil, "migrate-%d", n))
				if err != nil {
					bulkErrs <- err
				}
			}(i)
		}
		time.Sleep(20 * time.Millisecond)

		// Replication/catchup bulk RPCs (msgID=1, 7, 9) must complete immediately
		// without being blocked by saturated client bulk handlers.
		replBulkMsgIDs := []uint8{1, 7, 9}
		var replWG sync.WaitGroup
		replErrs := make(chan error, len(replBulkMsgIDs)*4)
		for _, msgID := range replBulkMsgIDs {
			for i := 0; i < 4; i++ {
				replWG.Add(1)
				go func(id uint8, seq int) {
					defer replWG.Done()
					req := fmt.Appendf(nil, "repl-bulk-%d-%d", id, seq)
					cctx, cancel := context.WithTimeout(context.Background(), 200*time.Millisecond)
					defer cancel()
					start := time.Now()
					respID, resp, err := cli.CallBulk(cctx, addr, id, req)
					elapsed := time.Since(start)
					if err != nil {
						replErrs <- fmt.Errorf("bulk msgID=%d seq=%d starved while client bulk handlers saturated: %w", id, seq, err)
						return
					}
					if respID != id || !bytes.Equal(resp, req) {
						replErrs <- fmt.Errorf("bulk msgID=%d seq=%d mismatch: got id=%d resp=%q", id, seq, respID, resp)
						return
					}
					if elapsed >= 50*time.Millisecond {
						replErrs <- fmt.Errorf("bulk msgID=%d seq=%d took %v (want <50ms)", id, seq, elapsed)
					}
				}(msgID, i)
			}
		}

		replWG.Wait()
		close(replErrs)
		for err := range replErrs {
			t.Fatal(err)
		}

		if got := maxBulkClientActive.Load(); got != bulkClientLimit {
			t.Fatalf("client bulk handler concurrency mismatch: got %d want %d", got, bulkClientLimit)
		}

		close(releaseBulkClients)
		bulkWG.Wait()
		close(bulkErrs)
		for err := range bulkErrs {
			t.Fatalf("client bulk RPC failed after release: %v", err)
		}
	})

	t.Run("priority ranges and defaults", func(t *testing.T) {
		for id := 0; id <= 255; id++ {
			msgID := uint8(id)
			wantCtrl := msgID >= 1 && msgID <= 31
			if got := isPriorityControlMsg(msgID); got != wantCtrl {
				t.Fatalf("isPriorityControlMsg(%d) = %v, want %v", msgID, got, wantCtrl)
			}
			wantCoord := msgID >= 64 && msgID <= 95 && msgID != msgIDWatchTableReq
			if got := isCoordinatorMsg(msgID); got != wantCoord {
				t.Fatalf("isCoordinatorMsg(%d) = %v, want %v", msgID, got, wantCoord)
			}
			wantBulk := msgID >= 1 && msgID <= 31
			if got := isPriorityBulkMsg(msgID); got != wantBulk {
				t.Fatalf("isPriorityBulkMsg(%d) = %v, want %v", msgID, got, wantBulk)
			}
		}

		def := (Config{}).withDefaults()
		if def.MaxConcurrentReplHandlers != 512 {
			t.Fatalf("default MaxConcurrentReplHandlers = %d, want 512", def.MaxConcurrentReplHandlers)
		}
		if def.MaxConcurrentCoordHandlers != defaultMaxConcurrentCoordHandlers {
			t.Fatalf("default MaxConcurrentCoordHandlers = %d, want %d", def.MaxConcurrentCoordHandlers, defaultMaxConcurrentCoordHandlers)
		}
		small := (Config{MaxConcurrentHandlers: 4}).withDefaults()
		if small.MaxConcurrentReplHandlers != 256 {
			t.Fatalf("small MaxConcurrentReplHandlers = %d, want 256", small.MaxConcurrentReplHandlers)
		}
	})
}

func TestCallBulkPooledReuseAndIdempotentRelease(t *testing.T) {
	srv := New(Config{})
	addr, err := srv.Listen("127.0.0.1:0", func(ctx context.Context, msgID uint8, payload []byte) (uint8, []byte, error) {
		// Echo payload directly to verify server-side bulk buffer pooling does
		// not recycle payload before enqueueMessage finishes copying chunks.
		return msgID, payload, nil
	})
	if err != nil {
		t.Fatalf("Listen: %v", err)
	}
	defer func() { _ = srv.Close() }()

	cli := New(Config{})
	defer func() { _ = cli.Close() }()

	ctx := context.Background()
	sizes := []int{64, 512 << 10, (1 << 20) + 12345, 4 << 20}
	for _, sz := range sizes {
		want := make([]byte, sz)
		for i := range want {
			want[i] = byte((i*31 + sz) & 0xff)
		}
		var wg sync.WaitGroup
		errCh := make(chan error, 8)
		for w := 0; w < 8; w++ {
			wg.Add(1)
			go func() {
				defer wg.Done()
				for iter := 0; iter < 4; iter++ {
					id, resp, release, cErr := cli.CallBulkPooled(ctx, addr, 2, want)
					if cErr != nil {
						errCh <- fmt.Errorf("CallBulkPooled(%d): %w", sz, cErr)
						return
					}
					if id != 2 || !bytes.Equal(resp, want) {
						release()
						errCh <- fmt.Errorf("CallBulkPooled(%d): mismatch len=%d", sz, len(resp))
						return
					}
					// Idempotent double release must be safe under -race.
					release()
					release()
				}
			}()
		}
		wg.Wait()
		close(errCh)
		for e := range errCh {
			t.Fatal(e)
		}
	}
}

type testSyncLogBuf struct {
	mu  sync.Mutex
	buf bytes.Buffer
}

func (b *testSyncLogBuf) Write(p []byte) (int, error) {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.buf.Write(p)
}

func (b *testSyncLogBuf) String() string {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.buf.String()
}

func TestAcceptedAuthTokensRotationAndRefusalLog(t *testing.T) {
	var logs testSyncLogBuf
	logr := logger.FromSlog(slog.New(slog.NewTextHandler(&logs, nil)), slog.LevelInfo)

	_, addr := startEchoServer(t, Config{
		AuthToken:          "token-new",
		AcceptedAuthTokens: []string{"token-old", "token-canary", "token-new", ""},
		Logger:             logr,
	}, func(_ context.Context, msgID uint8, payload []byte) (uint8, []byte, error) {
		return msgID, payload, nil
	})

	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()

	// Primary and every accepted rotation token succeed.
	for _, tok := range []string{"token-new", "token-old", "token-canary"} {
		cli := New(Config{AuthToken: tok})
		respID, resp, err := cli.Call(ctx, addr, 7, []byte("hello-"+tok))
		_ = cli.Close()
		if err != nil {
			t.Fatalf("Call with token %q failed: %v", tok, err)
		}
		if respID != 7 || string(resp) != "hello-"+tok {
			t.Fatalf("unexpected response for token %q: id=%d payload=%q", tok, respID, resp)
		}
	}

	// Empty and unknown tokens are rejected with ErrAuthFailed and rate-limited refusal logs.
	for _, bad := range []string{"", "token-wrong", "token-old-extra"} {
		cli := New(Config{AuthToken: bad})
		_, _, err := cli.Call(ctx, addr, 7, []byte("nope"))
		_ = cli.Close()
		if !errors.Is(err, ErrAuthFailed) {
			t.Fatalf("expected ErrAuthFailed for token %q, got %v", bad, err)
		}
	}

	deadline := time.Now().Add(3 * time.Second)
	for time.Now().Before(deadline) {
		if strings.Contains(logs.String(), "refused a connection") {
			break
		}
		time.Sleep(10 * time.Millisecond)
	}
	out := logs.String()
	if got := strings.Count(out, "refused a connection"); got != 1 {
		t.Fatalf("expected exactly 1 rate-limited refusal log, got %d:\n%s", got, out)
	}
	if !strings.Contains(out, "remote=127.0.0.1:") {
		t.Fatalf("expected refusal log to include remote address, got:\n%s", out)
	}
}

func TestLoopbackOnlyEnforcement(t *testing.T) {
	echo := func(_ context.Context, msgID uint8, payload []byte) (uint8, []byte, error) {
		return msgID, payload, nil
	}

	// Non-loopback listen addresses are rejected.
	for _, badAddr := range []string{"0.0.0.0:0", "[::]:0", ":0"} {
		tr := New(Config{LoopbackOnly: true})
		_, err := tr.Listen(badAddr, echo)
		_ = tr.Close()
		if !errors.Is(err, ErrLoopbackOnly) {
			t.Fatalf("Listen(%q) expected ErrLoopbackOnly, got %v", badAddr, err)
		}
	}

	// Loopback listen and dial succeed; non-loopback dials are rejected immediately.
	srv, addr := startEchoServer(t, Config{LoopbackOnly: true}, echo)
	_ = srv

	cli := New(Config{LoopbackOnly: true})
	t.Cleanup(func() { _ = cli.Close() })

	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()

	respID, resp, err := cli.Call(ctx, addr, 3, []byte("loopback-ok"))
	if err != nil || respID != 3 || string(resp) != "loopback-ok" {
		t.Fatalf("loopback Call failed: id=%d resp=%q err=%v", respID, resp, err)
	}

	for _, badTarget := range []string{"192.0.2.1:7000", "example.com:7000", "0.0.0.0:7000"} {
		if _, _, err := cli.Call(ctx, badTarget, 3, []byte("blocked")); !errors.Is(err, ErrLoopbackOnly) {
			t.Fatalf("Call(%q) expected ErrLoopbackOnly, got %v", badTarget, err)
		}
		if _, _, err := cli.CallBulk(ctx, badTarget, 3, []byte("blocked")); !errors.Is(err, ErrLoopbackOnly) {
			t.Fatalf("CallBulk(%q) expected ErrLoopbackOnly, got %v", badTarget, err)
		}
		if _, _, rel, err := cli.CallBulkPooled(ctx, badTarget, 3, []byte("blocked")); !errors.Is(err, ErrLoopbackOnly) {
			rel()
			t.Fatalf("CallBulkPooled(%q) expected ErrLoopbackOnly, got %v", badTarget, err)
		} else {
			rel()
		}
	}
}

func TestTCPClientCancelPropagatesAndFreesBulkHandlers(t *testing.T) {
	if def := (Config{}).withDefaults(); def.MaxConcurrentBulkHandlers != 256 {
		t.Fatalf("default MaxConcurrentBulkHandlers = %d, want 256", def.MaxConcurrentBulkHandlers)
	}

	const abandonedCount = 70
	var (
		stalledActive    atomic.Int32
		stalledCancelled atomic.Int32
		stalledEntered   atomic.Int32
		ctrlCancelled    atomic.Int32
		ctrlEntered      = make(chan struct{}, 1)
	)

	_, addr := startEchoServer(t, Config{}, func(ctx context.Context, msgID uint8, payload []byte) (uint8, []byte, error) {
		switch msgID {
		case 54: // Stalled bulk read
			stalledActive.Add(1)
			stalledEntered.Add(1)
			defer stalledActive.Add(-1)
			<-ctx.Done()
			stalledCancelled.Add(1)
			return 0, nil, ctx.Err()
		case 56: // Healthy bulk RPC
			return msgID, payload, nil
		case 63: // Stalled control RPC
			ctrlEntered <- struct{}{}
			<-ctx.Done()
			ctrlCancelled.Add(1)
			return 0, nil, ctx.Err()
		default:
			return msgID, payload, nil
		}
	})

	cli := New(Config{})
	defer func() { _ = cli.Close() }()

	// Warm up streams.
	if _, _, err := cli.CallBulk(context.Background(), addr, 56, []byte("warm")); err != nil {
		t.Fatalf("warmup CallBulk failed: %v", err)
	}

	// Launch 70 stalled bulk reads with a short client timeout. Even while all
	// 70 are in flight, a healthy bulk read must succeed immediately because
	// defaultMaxConcurrentBulkHandlers has headroom above 64.
	var wg sync.WaitGroup
	errCh := make(chan error, abandonedCount)
	for i := range abandonedCount {
		wg.Add(1)
		go func(n int) {
			defer wg.Done()
			cctx, cancel := context.WithTimeout(context.Background(), 80*time.Millisecond)
			defer cancel()
			_, _, err := cli.CallBulk(cctx, addr, 54, fmt.Appendf(nil, "stalled-%d", n))
			if !errors.Is(err, context.DeadlineExceeded) {
				errCh <- fmt.Errorf("stalled-%d: got %v, want DeadlineExceeded", n, err)
			}
		}(i)
	}

	deadline := time.Now().Add(2 * time.Second)
	for stalledEntered.Load() < abandonedCount && time.Now().Before(deadline) {
		time.Sleep(2 * time.Millisecond)
	}

	// Healthy bulk RPC succeeds while stalled reads are active.
	hctx, hcancel := context.WithTimeout(context.Background(), 200*time.Millisecond)
	_, resp, err := cli.CallBulk(hctx, addr, 56, []byte("healthy-during-stall"))
	hcancel()
	if err != nil || string(resp) != "healthy-during-stall" {
		t.Fatalf("healthy CallBulk failed during stalled reads: err=%v resp=%q", err, resp)
	}

	wg.Wait()
	close(errCh)
	for err := range errCh {
		t.Fatal(err)
	}

	// Client timeouts must propagate flagCancel to the server so all 70 stalled
	// handlers exit promptly and release their bulk handler slots.
	deadline = time.Now().Add(2 * time.Second)
	for (stalledActive.Load() > 0 || stalledCancelled.Load() < abandonedCount) && time.Now().Before(deadline) {
		time.Sleep(5 * time.Millisecond)
	}
	if got := stalledActive.Load(); got != 0 {
		t.Fatalf("expected 0 active stalled bulk handlers after client cancel, got %d (cancelled=%d)",
			got, stalledCancelled.Load())
	}
	if got := stalledCancelled.Load(); got != abandonedCount {
		t.Fatalf("expected %d cancelled bulk handlers, got %d", abandonedCount, got)
	}

	// Verify control-lane cancellation propagation as well.
	ctrlCtx, ctrlCancel := context.WithCancel(context.Background())
	ctrlDone := make(chan error, 1)
	go func() {
		_, _, callErr := cli.Call(ctrlCtx, addr, 63, []byte("stalled-ctrl"))
		ctrlDone <- callErr
	}()
	select {
	case <-ctrlEntered:
	case <-time.After(2 * time.Second):
		t.Fatal("control handler never entered")
	}
	ctrlCancel()
	if err := <-ctrlDone; !errors.Is(err, context.Canceled) {
		t.Fatalf("control Call got %v, want context.Canceled", err)
	}
	deadline = time.Now().Add(2 * time.Second)
	for ctrlCancelled.Load() == 0 && time.Now().Before(deadline) {
		time.Sleep(5 * time.Millisecond)
	}
	if ctrlCancelled.Load() != 1 {
		t.Fatalf("expected control handler ctx to be cancelled, count=%d", ctrlCancelled.Load())
	}

	// Both lanes remain healthy after cancellations.
	if _, resp, err := cli.CallBulk(context.Background(), addr, 56, []byte("post-cancel-bulk")); err != nil || string(resp) != "post-cancel-bulk" {
		t.Fatalf("post-cancel CallBulk failed: err=%v resp=%q", err, resp)
	}
	if _, resp, err := cli.Call(context.Background(), addr, 56, []byte("post-cancel-ctrl")); err != nil || string(resp) != "post-cancel-ctrl" {
		t.Fatalf("post-cancel Call failed: err=%v resp=%q", err, resp)
	}
}

func TestTCPCancelUnblocksWhenBulkHandlerSemSaturatedWithQueuedRequests(t *testing.T) {
	const (
		bulkCap      = defaultMaxConcurrentBulkHandlers // 256
		queuedCancel = 8
		queuedOK     = 16
	)

	var (
		stalledActive    atomic.Int32
		stalledEntered   atomic.Int32
		stalledCancelled atomic.Int32
		queuedRan        atomic.Int32
		cancelledQueued  atomic.Int32
	)

	_, addr := startEchoServer(t, Config{
		MaxConcurrentBulkHandlers: bulkCap,
	}, func(ctx context.Context, msgID uint8, payload []byte) (uint8, []byte, error) {
		switch msgID {
		case 54: // Stalled bulk handler occupying all bulkCap slots.
			stalledActive.Add(1)
			stalledEntered.Add(1)
			defer stalledActive.Add(-1)
			<-ctx.Done()
			stalledCancelled.Add(1)
			return 0, nil, ctx.Err()
		case 55: // Queued request that should be cancelled before running.
			cancelledQueued.Add(1)
			return msgID, payload, nil
		case 56: // Queued request that should complete once slots free.
			queuedRan.Add(1)
			return msgID, payload, nil
		default:
			return msgID, payload, nil
		}
	})

	// Use a single bulk stream so stalled requests, overflow requests, and cancel
	// frames all share the same TCP stream readLoop.
	cli := New(Config{BulkStreamsPerNode: 1})
	defer func() { _ = cli.Close() }()

	if _, resp, err := cli.CallBulk(context.Background(), addr, 60, []byte("warm")); err != nil || string(resp) != "warm" {
		t.Fatalf("warmup CallBulk failed: err=%v resp=%q", err, resp)
	}

	// 1. Saturate all 256 bulk handler slots on the single stream.
	stalledCtx, cancelStalled := context.WithCancel(context.Background())
	defer cancelStalled()

	var stalledWG sync.WaitGroup
	stalledErrs := make(chan error, bulkCap)
	for i := range bulkCap {
		stalledWG.Add(1)
		go func(n int) {
			defer stalledWG.Done()
			_, _, err := cli.CallBulk(stalledCtx, addr, 54, fmt.Appendf(nil, "stall-%d", n))
			if !errors.Is(err, context.Canceled) {
				stalledErrs <- fmt.Errorf("stall-%d: got %v, want context.Canceled", n, err)
			}
		}(i)
	}

	deadline := time.Now().Add(5 * time.Second)
	for stalledEntered.Load() < bulkCap && time.Now().Before(deadline) {
		time.Sleep(2 * time.Millisecond)
	}
	if got := stalledEntered.Load(); got != bulkCap {
		t.Fatalf("expected %d stalled bulk handlers to enter, got %d", bulkCap, got)
	}

	// 2. Send overflow requests (#257..#280) behind the 256 saturated slots on the
	// same stream. Previously, request #257 wedged serverStream.readLoop on
	// bulkHandlerSem so subsequent flagCancel frames could never be read.
	queuedCancelCtx, cancelQueued := context.WithCancel(context.Background())
	defer cancelQueued()

	var queuedCancelWG sync.WaitGroup
	for i := range queuedCancel {
		queuedCancelWG.Add(1)
		go func(n int) {
			defer queuedCancelWG.Done()
			_, _, _ = cli.CallBulk(queuedCancelCtx, addr, 55, fmt.Appendf(nil, "qcancel-%d", n))
		}(i)
	}

	var queuedOKWG sync.WaitGroup
	queuedOKErrs := make(chan error, queuedOK)
	for i := range queuedOK {
		queuedOKWG.Add(1)
		go func(n int) {
			defer queuedOKWG.Done()
			want := fmt.Appendf(nil, "qok-%d", n)
			ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
			defer cancel()
			_, resp, err := cli.CallBulk(ctx, addr, 56, want)
			if err != nil {
				queuedOKErrs <- fmt.Errorf("qok-%d: %v", n, err)
				return
			}
			if !bytes.Equal(resp, want) {
				queuedOKErrs <- fmt.Errorf("qok-%d: resp=%q want=%q", n, resp, want)
			}
		}(i)
	}

	// Give the overflow requests time to reach the server and queue behind bulkHandlerSem.
	time.Sleep(40 * time.Millisecond)

	// 3. Cancel the queued-to-cancel requests first while slots are still full,
	// then cancel all 256 stalled handlers. Cancel frames must be read promptly.
	cancelQueued()
	queuedCancelWG.Wait()
	time.Sleep(25 * time.Millisecond)

	cancelStalled()
	stalledWG.Wait()
	close(stalledErrs)
	for err := range stalledErrs {
		t.Fatal(err)
	}

	deadline = time.Now().Add(3 * time.Second)
	for (stalledActive.Load() > 0 || stalledCancelled.Load() < bulkCap) && time.Now().Before(deadline) {
		time.Sleep(5 * time.Millisecond)
	}
	if got := stalledActive.Load(); got != 0 {
		t.Fatalf("expected 0 active stalled handlers after cancel, got %d (cancelled=%d)", got, stalledCancelled.Load())
	}
	if got := stalledCancelled.Load(); got != bulkCap {
		t.Fatalf("expected %d cancelled stalled handlers, got %d", bulkCap, got)
	}

	// 4. All non-cancelled overflow requests must now run and succeed.
	queuedOKWG.Wait()
	close(queuedOKErrs)
	for err := range queuedOKErrs {
		t.Fatal(err)
	}
	if got := queuedRan.Load(); got != queuedOK {
		t.Fatalf("expected %d queued OK handlers to run, got %d", queuedOK, got)
	}
	if got := cancelledQueued.Load(); got != 0 {
		t.Fatalf("expected 0 cancelled queued handlers to run, got %d", got)
	}
}

func TestHandshakeNegotiation(t *testing.T) {
	const (
		capA uint64 = 1 << 0
		capB uint64 = 1 << 1
		capC uint64 = 1 << 2
	)

	newTestPair := func(t *testing.T, srvCfg, cliCfg Config, handler Handler) (*Transport, *Transport, string) {
		t.Helper()
		srv, addr := startEchoServer(t, srvCfg, handler)
		cli := New(cliCfg)
		t.Cleanup(func() { _ = cli.Close() })
		return srv, cli, addr
	}

	t.Run("PeerHandshake helper on empty and nil context", func(t *testing.T) {
		var nilCtx context.Context
		if info, ok := PeerHandshake(nilCtx); ok || info != (HandshakeInfo{}) {
			t.Fatalf("PeerHandshake(nil) = (%+v, %v), want (zero, false)", info, ok)
		}
		if info, ok := PeerHandshake(context.Background()); ok || info != (HandshakeInfo{}) {
			t.Fatalf("PeerHandshake(background) = (%+v, %v), want (zero, false)", info, ok)
		}
	})

	t.Run("matching versions and capabilities negotiate max version and intersection", func(t *testing.T) {
		var srvGot atomic.Pointer[HandshakeInfo]
		_, cli, addr := newTestPair(
			t,
			Config{
				MinProtocolVersion: 1,
				MaxProtocolVersion: 2,
				Capabilities:       capA | capB,
			},
			Config{
				MinProtocolVersion: 1,
				MaxProtocolVersion: 2,
				Capabilities:       capA | capC,
			},
			func(ctx context.Context, msgID uint8, payload []byte) (uint8, []byte, error) {
				hs, ok := PeerHandshake(ctx)
				if !ok {
					return 0, nil, errors.New("missing PeerHandshake in handler context")
				}
				srvGot.Store(&hs)
				return msgID, payload, nil
			},
		)

		ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
		defer cancel()

		respID, resp, err := cli.Call(ctx, addr, 7, []byte("ping"))
		if err != nil {
			t.Fatalf("Call failed: %v", err)
		}
		if respID != 7 || string(resp) != "ping" {
			t.Fatalf("unexpected reply: id=%d body=%q", respID, resp)
		}

		want := HandshakeInfo{Version: 2, Capabilities: capA}
		if got := srvGot.Load(); got == nil || *got != want {
			t.Fatalf("server PeerHandshake = %v, want %+v", got, want)
		}

		cli.peersMu.RLock()
		pool := cli.peers[addr]
		cli.peersMu.RUnlock()
		var cs *clientStream
		for i := range pool.control {
			if s := pool.control[i].stream.Load(); s != nil {
				cs = s
				break
			}
		}
		if cs == nil {
			t.Fatal("expected pooled client control stream")
		}
		if cs.handshake != want {
			t.Fatalf("clientStream.handshake = %+v, want %+v", cs.handshake, want)
		}
	})

	t.Run("defaults negotiate DefaultProtocolVersion and DefaultCapabilities", func(t *testing.T) {
		var srvGot atomic.Pointer[HandshakeInfo]
		_, cli, addr := newTestPair(t, Config{}, Config{}, func(ctx context.Context, msgID uint8, payload []byte) (uint8, []byte, error) {
			hs, ok := PeerHandshake(ctx)
			if !ok {
				return 0, nil, errors.New("missing PeerHandshake")
			}
			srvGot.Store(&hs)
			return msgID, payload, nil
		})

		ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
		defer cancel()
		if _, _, err := cli.Call(ctx, addr, 1, []byte("hi")); err != nil {
			t.Fatalf("Call failed: %v", err)
		}
		want := HandshakeInfo{Version: DefaultProtocolVersion, Capabilities: DefaultCapabilities}
		if got := srvGot.Load(); got == nil || *got != want {
			t.Fatalf("server PeerHandshake = %v, want %+v", got, want)
		}
	})

	t.Run("overlapping ranges negotiate highest common version and intersected capabilities", func(t *testing.T) {
		cases := []struct {
			name                           string
			srvMin, srvMax                 uint8
			srvCaps                        uint64
			cliMin, cliMax                 uint8
			cliCaps                        uint64
			wantVersion                    uint8
			wantCaps                       uint64
		}{
			{
				name:        "client [1,2] vs server [2,3]",
				srvMin:      2,
				srvMax:      3,
				srvCaps:     capA | capB | capC,
				cliMin:      1,
				cliMax:      2,
				cliCaps:     capB | capC,
				wantVersion: 2,
				wantCaps:    capB | capC,
			},
			{
				name:        "client [2,3] vs server [1,2]",
				srvMin:      1,
				srvMax:      2,
				srvCaps:     capB,
				cliMin:      2,
				cliMax:      3,
				cliCaps:     capC,
				wantVersion: 2,
				wantCaps:    0,
			},
			{
				name:        "client [1,4] vs server [2,3]",
				srvMin:      2,
				srvMax:      3,
				srvCaps:     capA | capC,
				cliMin:      1,
				cliMax:      4,
				cliCaps:     capA | capB,
				wantVersion: 3,
				wantCaps:    capA,
			},
		}

		for _, tc := range cases {
			t.Run(tc.name, func(t *testing.T) {
				var srvGot atomic.Pointer[HandshakeInfo]
				_, cli, addr := newTestPair(
					t,
					Config{
						MinProtocolVersion: tc.srvMin,
						MaxProtocolVersion: tc.srvMax,
						Capabilities:       tc.srvCaps,
					},
					Config{
						MinProtocolVersion: tc.cliMin,
						MaxProtocolVersion: tc.cliMax,
						Capabilities:       tc.cliCaps,
					},
					func(ctx context.Context, msgID uint8, payload []byte) (uint8, []byte, error) {
						hs, ok := PeerHandshake(ctx)
						if !ok {
							return 0, nil, errors.New("missing PeerHandshake")
						}
						srvGot.Store(&hs)
						return msgID, payload, nil
					},
				)

				ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
				defer cancel()
				if _, _, err := cli.Call(ctx, addr, 1, []byte("ok")); err != nil {
					t.Fatalf("Call failed: %v", err)
				}
				want := HandshakeInfo{Version: tc.wantVersion, Capabilities: tc.wantCaps}
				if got := srvGot.Load(); got == nil || *got != want {
					t.Fatalf("server PeerHandshake = %v, want %+v", got, want)
				}
			})
		}
	})

	t.Run("disjoint version ranges fail with ErrBadHandshake", func(t *testing.T) {
		cases := []struct {
			name           string
			srvMin, srvMax uint8
			cliMin, cliMax uint8
		}{
			{name: "client [1,1] vs server [2,2]", srvMin: 2, srvMax: 2, cliMin: 1, cliMax: 1},
			{name: "client [3,4] vs server [1,2]", srvMin: 1, srvMax: 2, cliMin: 3, cliMax: 4},
		}
		for _, tc := range cases {
			t.Run(tc.name, func(t *testing.T) {
				_, cli, addr := newTestPair(
					t,
					Config{MinProtocolVersion: tc.srvMin, MaxProtocolVersion: tc.srvMax},
					Config{MinProtocolVersion: tc.cliMin, MaxProtocolVersion: tc.cliMax},
					func(ctx context.Context, msgID uint8, payload []byte) (uint8, []byte, error) {
						return msgID, payload, nil
					},
				)
				ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
				defer cancel()
				_, _, err := cli.Call(ctx, addr, 1, []byte("nope"))
				if !errors.Is(err, ErrBadHandshake) {
					t.Fatalf("err = %v, want ErrBadHandshake", err)
				}
			})
		}
	})

	t.Run("invalid range min > max fails with ErrBadHandshake", func(t *testing.T) {
		// 1. Client advertises min > max over a real Transport connection.
		_, cli, addr := newTestPair(
			t,
			Config{MinProtocolVersion: 1, MaxProtocolVersion: 3},
			Config{MinProtocolVersion: 3, MaxProtocolVersion: 2},
			func(ctx context.Context, msgID uint8, payload []byte) (uint8, []byte, error) {
				return msgID, payload, nil
			},
		)
		ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
		defer cancel()
		if _, _, err := cli.Call(ctx, addr, 1, []byte("bad")); !errors.Is(err, ErrBadHandshake) {
			t.Fatalf("client min > max: err = %v, want ErrBadHandshake", err)
		}

		// 2. Direct serverHandshake unit check for min > max and min == 0.
		for _, bad := range []struct {
			name               string
			cliMin, cliMax     uint8
			srvMin, srvMax     uint8
		}{
			{name: "client min > max", cliMin: 3, cliMax: 2, srvMin: 1, srvMax: 3},
			{name: "client min == 0", cliMin: 0, cliMax: 2, srvMin: 1, srvMax: 3},
			{name: "server min > max", cliMin: 1, cliMax: 2, srvMin: 3, srvMax: 2},
		} {
			t.Run(bad.name, func(t *testing.T) {
				c1, c2 := net.Pipe()
				defer func() { _ = c1.Close(); _ = c2.Close() }()

				srvErrCh := make(chan error, 1)
				go func() {
					_, _, err := serverHandshake(c2, nil, bad.srvMin, bad.srvMax, DefaultCapabilities)
					srvErrCh <- err
				}()

				_, cliErr := clientHandshake(context.Background(), c1, laneControl, "", bad.cliMin, bad.cliMax, DefaultCapabilities, time.Second)
				srvErr := <-srvErrCh
				if !errors.Is(cliErr, ErrBadHandshake) {
					t.Fatalf("clientHandshake err = %v, want ErrBadHandshake", cliErr)
				}
				if !errors.Is(srvErr, ErrBadHandshake) {
					t.Fatalf("serverHandshake err = %v, want ErrBadHandshake", srvErr)
				}
			})
		}
	})

	t.Run("auth failure returns ErrAuthFailed cleanly", func(t *testing.T) {
		_, cli, addr := newTestPair(
			t,
			Config{
				AuthToken:          "secret-token",
				MinProtocolVersion: 1,
				MaxProtocolVersion: 2,
				Capabilities:       capA | capB,
			},
			Config{
				AuthToken:          "wrong-token",
				MinProtocolVersion: 1,
				MaxProtocolVersion: 2,
				Capabilities:       capA | capB,
			},
			func(ctx context.Context, msgID uint8, payload []byte) (uint8, []byte, error) {
				return msgID, payload, nil
			},
		)
		ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
		defer cancel()
		_, _, err := cli.Call(ctx, addr, 1, []byte("auth"))
		if !errors.Is(err, ErrAuthFailed) {
			t.Fatalf("err = %v, want ErrAuthFailed", err)
		}
	})

	t.Run("raw wire layout matches specification", func(t *testing.T) {
		c1, c2 := net.Pipe()
		defer func() { _ = c1.Close(); _ = c2.Close() }()

		const (
			cliMin  = uint8(1)
			cliMax  = uint8(3)
			cliCaps = uint64(0x0102030405060708)
			srvCaps = uint64(0x0002000400060008)
			token   = "tok123"
		)

		done := make(chan struct{})
		var rawClient []byte
		var srvErr error
		go func() {
			defer close(done)
			rawClient = make([]byte, handshakeHeaderLen+len(token))
			if _, srvErr = io.ReadFull(c2, rawClient); srvErr != nil {
				return
			}
			var reply [handshakeAckReplyLen]byte
			reply[0] = handshakeAckOK
			reply[1] = 2
			binary.BigEndian.PutUint64(reply[2:10], cliCaps&srvCaps)
			_, srvErr = c2.Write(reply[:])
		}()

		hs, err := clientHandshake(context.Background(), c1, laneBulk, token, cliMin, cliMax, cliCaps, time.Second)
		<-done
		if srvErr != nil {
			t.Fatalf("mock server err: %v", srvErr)
		}
		if err != nil {
			t.Fatalf("clientHandshake err: %v", err)
		}
		if string(rawClient[0:6]) != handshakeMagic {
			t.Fatalf("magic = %q, want %q", rawClient[0:6], handshakeMagic)
		}
		if rawClient[6] != cliMin || rawClient[7] != cliMax || rawClient[8] != laneBulk {
			t.Fatalf("version/lane bytes = [%d, %d, %d], want [%d, %d, %d]", rawClient[6], rawClient[7], rawClient[8], cliMin, cliMax, laneBulk)
		}
		if gotCaps := binary.BigEndian.Uint64(rawClient[9:17]); gotCaps != cliCaps {
			t.Fatalf("client caps = %#x, want %#x", gotCaps, cliCaps)
		}
		if gotTokLen := binary.BigEndian.Uint16(rawClient[17:19]); int(gotTokLen) != len(token) {
			t.Fatalf("tokenLen = %d, want %d", gotTokLen, len(token))
		}
		if string(rawClient[19:]) != token {
			t.Fatalf("token = %q, want %q", rawClient[19:], token)
		}
		wantHS := HandshakeInfo{Version: 2, Capabilities: cliCaps & srvCaps}
		if hs != wantHS {
			t.Fatalf("HandshakeInfo = %+v, want %+v", hs, wantHS)
		}
	})

	t.Run("server echoing unsupported capability bits fails with ErrBadHandshake", func(t *testing.T) {
		cases := []struct {
			name    string
			cliCaps uint64
			srvEcho uint64
		}{
			{
				name:    "extra capability bit added",
				cliCaps: capA,
				srvEcho: capA | capB,
			},
			{
				name:    "non-zero bit when client advertised zero",
				cliCaps: 0,
				srvEcho: capA,
			},
		}
		for _, tc := range cases {
			t.Run(tc.name, func(t *testing.T) {
				c1, c2 := net.Pipe()
				defer func() { _ = c1.Close(); _ = c2.Close() }()

				done := make(chan struct{})
				var srvErr error
				go func() {
					defer close(done)
					hdr := make([]byte, handshakeHeaderLen)
					if _, srvErr = io.ReadFull(c2, hdr); srvErr != nil {
						return
					}
					var reply [handshakeAckReplyLen]byte
					reply[0] = handshakeAckOK
					reply[1] = MinProtocolVersion
					binary.BigEndian.PutUint64(reply[2:10], tc.srvEcho)
					_, srvErr = c2.Write(reply[:])
				}()

				_, err := clientHandshake(context.Background(), c1, laneControl, "", MinProtocolVersion, MaxProtocolVersion, tc.cliCaps, time.Second)
				<-done
				if srvErr != nil {
					t.Fatalf("mock server err: %v", srvErr)
				}
				if !errors.Is(err, ErrBadHandshake) {
					t.Fatalf("clientHandshake err = %v, want ErrBadHandshake", err)
				}
			})
		}
	})

	t.Run("withDefaults clamps MaxProtocolVersion and honors DisableDefaultCapabilities", func(t *testing.T) {
		clamped := (Config{MinProtocolVersion: 2}).withDefaults()
		if clamped.MinProtocolVersion != 2 || clamped.MaxProtocolVersion != 2 {
			t.Fatalf("clamped versions = [%d, %d], want [2, 2]", clamped.MinProtocolVersion, clamped.MaxProtocolVersion)
		}

		zeroCaps := (Config{DisableDefaultCapabilities: true}).withDefaults()
		if zeroCaps.Capabilities != 0 {
			t.Fatalf("Capabilities with DisableDefaultCapabilities = %#x, want 0", zeroCaps.Capabilities)
		}

		explicitCaps := (Config{Capabilities: capA, DisableDefaultCapabilities: true}).withDefaults()
		if explicitCaps.Capabilities != capA {
			t.Fatalf("explicit Capabilities with DisableDefaultCapabilities = %#x, want %#x", explicitCaps.Capabilities, capA)
		}

		var srvGot atomic.Pointer[HandshakeInfo]
		_, cli, addr := newTestPair(
			t,
			Config{
				MinProtocolVersion: 2,
				MaxProtocolVersion: 3,
				Capabilities:       DefaultCapabilities,
			},
			Config{
				MinProtocolVersion:         2,
				DisableDefaultCapabilities: true,
			},
			func(ctx context.Context, msgID uint8, payload []byte) (uint8, []byte, error) {
				hs, ok := PeerHandshake(ctx)
				if !ok {
					return 0, nil, errors.New("missing PeerHandshake")
				}
				srvGot.Store(&hs)
				return msgID, payload, nil
			},
		)

		ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
		defer cancel()
		if _, _, err := cli.Call(ctx, addr, 1, []byte("ok")); err != nil {
			t.Fatalf("Call failed: %v", err)
		}
		want := HandshakeInfo{Version: 2, Capabilities: 0}
		if got := srvGot.Load(); got == nil || *got != want {
			t.Fatalf("server PeerHandshake = %v, want %+v", got, want)
		}
	})
}
