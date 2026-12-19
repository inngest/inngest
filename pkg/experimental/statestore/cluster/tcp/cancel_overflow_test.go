package tcp

import (
	"bytes"
	"context"
	"encoding/binary"
	"errors"
	"fmt"
	"io"
	"net"
	"sync"
	"sync/atomic"
	"testing"
	"time"
)

func waitForPendingCount(t *testing.T, srv *Transport, want int) {
	t.Helper()
	deadline := time.Now().Add(3 * time.Second)
	for time.Now().Before(deadline) {
		srv.srvMu.Lock()
		var got int
		for ss := range srv.srvStreams {
			ss.normalPending.mu.Lock()
			got += ss.normalPending.count
			ss.normalPending.mu.Unlock()
		}
		srv.srvMu.Unlock()
		if got >= want {
			return
		}
		time.Sleep(2 * time.Millisecond)
	}
	t.Fatalf("timed out waiting for server pending count >= %d", want)
}

func waitForPendingBytes(t *testing.T, srv *Transport, want int) {
	t.Helper()
	deadline := time.Now().Add(3 * time.Second)
	for time.Now().Before(deadline) {
		srv.srvMu.Lock()
		var got int
		for ss := range srv.srvStreams {
			ss.normalPending.mu.Lock()
			got += ss.normalPending.bytes
			ss.normalPending.mu.Unlock()
		}
		srv.srvMu.Unlock()
		if got >= want {
			return
		}
		time.Sleep(2 * time.Millisecond)
	}
	t.Fatalf("timed out waiting for server pending bytes >= %d", want)
}

func TestCancelUnblocksBehindPendingCountOverflow(t *testing.T) {
	const (
		normalMsgID  = uint8(40)
		pendingCount = 256
	)

	activeEntered := make(chan struct{}, 1)
	activeCanceled := make(chan struct{}, 1)

	srv, addr := startEchoServer(t, Config{
		MaxConcurrentHandlers: 1,
	}, func(ctx context.Context, msgID uint8, payload []byte) (uint8, []byte, error) {
		if msgID == normalMsgID && string(payload) == "active-blocker" {
			activeEntered <- struct{}{}
			<-ctx.Done()
			activeCanceled <- struct{}{}
			return 0, nil, ctx.Err()
		}
		return msgID, payload, nil
	})

	cli := New(Config{ControlStreamsPerNode: 1})
	defer func() { _ = cli.Close() }()

	if _, resp, err := cli.Call(context.Background(), addr, normalMsgID, []byte("warm")); err != nil || string(resp) != "warm" {
		t.Fatalf("warmup Call failed: err=%v resp=%q", err, resp)
	}

	// 1. Occupy the single normal handler slot.
	activeCtx, cancelActive := context.WithCancel(context.Background())
	defer cancelActive()
	activeDone := make(chan error, 1)
	go func() {
		_, _, err := cli.Call(activeCtx, addr, normalMsgID, []byte("active-blocker"))
		activeDone <- err
	}()
	select {
	case <-activeEntered:
	case <-time.After(3 * time.Second):
		t.Fatal("active blocker never entered handler")
	}

	// 2. Fill all 256 pending slots on the single control stream.
	pendingCtx, cancelPending := context.WithCancel(context.Background())
	defer cancelPending()
	var pendingWG sync.WaitGroup
	for i := range pendingCount {
		pendingWG.Add(1)
		go func(n int) {
			defer pendingWG.Done()
			_, _, _ = cli.Call(pendingCtx, addr, normalMsgID, fmt.Appendf(nil, "pending-%d", n))
		}(i)
	}
	waitForPendingCount(t, srv, pendingCount)

	// 3. Send an overflow request (#257). It must fail fast with ErrOverloaded
	// rather than stalling serverStream.readLoop.
	overflowCtx, cancelOverflow := context.WithTimeout(context.Background(), time.Second)
	defer cancelOverflow()
	start := time.Now()
	_, _, err := cli.Call(overflowCtx, addr, normalMsgID, []byte("overflow-257"))
	if !errors.Is(err, ErrOverloaded) {
		t.Fatalf("overflow Call err = %v, want ErrOverloaded", err)
	}
	if elapsed := time.Since(start); elapsed > 200*time.Millisecond {
		t.Fatalf("overflow Call took %v, want fast fail <200ms", elapsed)
	}

	// 4. Cancel the active handler. The flagCancel frame must be read promptly
	// behind the overflow request and cancel the active handler context.
	cancelStart := time.Now()
	cancelActive()
	select {
	case <-activeCanceled:
		if elapsed := time.Since(cancelStart); elapsed > 200*time.Millisecond {
			t.Fatalf("active handler cancel took %v, want <200ms", elapsed)
		}
	case <-time.After(time.Second):
		t.Fatal("flagCancel stalled behind overflow request")
	}
	if err := <-activeDone; !errors.Is(err, context.Canceled) {
		t.Fatalf("active Call err = %v, want context.Canceled", err)
	}

	cancelPending()
	pendingWG.Wait()

	// 5. Stream must remain healthy and framing intact for subsequent requests.
	id, resp, err := cli.Call(context.Background(), addr, normalMsgID, []byte("after-overflow"))
	if err != nil {
		t.Fatalf("post-overflow Call failed: %v", err)
	}
	if id != normalMsgID || string(resp) != "after-overflow" {
		t.Fatalf("post-overflow response = (%d, %q), want (%d, %q)", id, resp, normalMsgID, "after-overflow")
	}
}

func TestCancelUnblocksBehindPendingByteBudgetOverflow(t *testing.T) {
	const (
		normalMsgID      = uint8(41)
		chunkPayloadSize = 256 << 10 // MaxSmallFrameBytes; 16 frames = 4 MiB maxPendingBytes
		fillFrames       = 16
	)

	activeEntered := make(chan struct{}, 1)
	activeCanceled := make(chan struct{}, 1)

	srv, addr := startEchoServer(t, Config{
		MaxConcurrentHandlers: 1,
	}, func(ctx context.Context, msgID uint8, payload []byte) (uint8, []byte, error) {
		if msgID == normalMsgID && string(payload) == "active-blocker" {
			activeEntered <- struct{}{}
			<-ctx.Done()
			activeCanceled <- struct{}{}
			return 0, nil, ctx.Err()
		}
		return msgID, payload, nil
	})

	cli := New(Config{ControlStreamsPerNode: 1})
	defer func() { _ = cli.Close() }()

	if _, resp, err := cli.Call(context.Background(), addr, normalMsgID, []byte("warm")); err != nil || string(resp) != "warm" {
		t.Fatalf("warmup Call failed: err=%v resp=%q", err, resp)
	}

	activeCtx, cancelActive := context.WithCancel(context.Background())
	defer cancelActive()
	activeDone := make(chan error, 1)
	go func() {
		_, _, err := cli.Call(activeCtx, addr, normalMsgID, []byte("active-blocker"))
		activeDone <- err
	}()
	select {
	case <-activeEntered:
	case <-time.After(3 * time.Second):
		t.Fatal("active blocker never entered handler")
	}

	// Fill the 4 MiB control pending byte budget with 16 x 256 KiB frames
	// (well below the 256-request pending count cap).
	bigSmall := bytes.Repeat([]byte("b"), chunkPayloadSize)
	pendingCtx, cancelPending := context.WithCancel(context.Background())
	defer cancelPending()
	var pendingWG sync.WaitGroup
	for range fillFrames {
		pendingWG.Add(1)
		go func() {
			defer pendingWG.Done()
			_, _, _ = cli.Call(pendingCtx, addr, normalMsgID, bigSmall)
		}()
	}
	waitForPendingBytes(t, srv, fillFrames*chunkPayloadSize)

	// Next large control frame exceeds maxPendingBytes and must be drained and
	// rejected immediately with ErrOverloaded.
	overflowCtx, cancelOverflow := context.WithTimeout(context.Background(), time.Second)
	defer cancelOverflow()
	start := time.Now()
	_, _, err := cli.Call(overflowCtx, addr, normalMsgID, bigSmall)
	if !errors.Is(err, ErrOverloaded) {
		t.Fatalf("byte-budget overflow Call err = %v, want ErrOverloaded", err)
	}
	if elapsed := time.Since(start); elapsed > 200*time.Millisecond {
		t.Fatalf("byte-budget overflow Call took %v, want <200ms", elapsed)
	}

	cancelStart := time.Now()
	cancelActive()
	select {
	case <-activeCanceled:
		if elapsed := time.Since(cancelStart); elapsed > 200*time.Millisecond {
			t.Fatalf("active handler cancel took %v, want <200ms", elapsed)
		}
	case <-time.After(time.Second):
		t.Fatal("flagCancel stalled behind byte-budget overflow")
	}
	if err := <-activeDone; !errors.Is(err, context.Canceled) {
		t.Fatalf("active Call err = %v, want context.Canceled", err)
	}

	cancelPending()
	pendingWG.Wait()

	id, resp, err := cli.Call(context.Background(), addr, normalMsgID, []byte("post-byte-overflow"))
	if err != nil {
		t.Fatalf("post-byte-overflow Call failed: %v", err)
	}
	if id != normalMsgID || string(resp) != "post-byte-overflow" {
		t.Fatalf("post-byte-overflow response = (%d, %q)", id, resp)
	}
}

func TestPriorityFrameBehindOverflowRunsPromptly(t *testing.T) {
	t.Run("control lane", func(t *testing.T) {
		const (
			normalMsgID   = uint8(42)
			priorityMsgID = uint8(1)
			coordMsgID    = uint8(64)
			pendingCount  = 256
		)

		activeEntered := make(chan struct{}, 1)
		releaseActive := make(chan struct{})

		srv, addr := startEchoServer(t, Config{
			MaxConcurrentHandlers:     1,
			MaxConcurrentReplHandlers: 4,
		}, func(ctx context.Context, msgID uint8, payload []byte) (uint8, []byte, error) {
			if msgID == normalMsgID && string(payload) == "block" {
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

		cli := New(Config{ControlStreamsPerNode: 1})
		defer func() { _ = cli.Close() }()

		if _, resp, err := cli.Call(context.Background(), addr, priorityMsgID, []byte("warm")); err != nil || string(resp) != "warm" {
			t.Fatalf("warmup failed: err=%v resp=%q", err, resp)
		}

		activeCtx, cancelActive := context.WithCancel(context.Background())
		defer cancelActive()
		activeDone := make(chan error, 1)
		go func() {
			_, _, err := cli.Call(activeCtx, addr, normalMsgID, []byte("block"))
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
		for i := range pendingCount {
			pendingWG.Add(1)
			go func(n int) {
				defer pendingWG.Done()
				_, _, _ = cli.Call(pendingCtx, addr, normalMsgID, fmt.Appendf(nil, "p-%d", n))
			}(i)
		}
		waitForPendingCount(t, srv, pendingCount)

		// Send an overflow normal request, then immediately send priority
		// replication and coordinator requests on the exact same control stream.
		_, _, err := cli.Call(context.Background(), addr, normalMsgID, []byte("overflow"))
		if !errors.Is(err, ErrOverloaded) {
			t.Fatalf("normal overflow err = %v, want ErrOverloaded", err)
		}

		for _, pid := range []uint8{priorityMsgID, coordMsgID} {
			pctx, pcancel := context.WithTimeout(context.Background(), 200*time.Millisecond)
			want := fmt.Appendf(nil, "priority-%d", pid)
			start := time.Now()
			respID, resp, perr := cli.Call(pctx, addr, pid, want)
			pcancel()
			if perr != nil {
				t.Fatalf("priority msgID=%d behind overflow failed: %v", pid, perr)
			}
			if respID != pid || !bytes.Equal(resp, want) {
				t.Fatalf("priority msgID=%d mismatch: got (%d, %q)", pid, respID, resp)
			}
			if elapsed := time.Since(start); elapsed > 100*time.Millisecond {
				t.Fatalf("priority msgID=%d took %v, want <100ms", pid, elapsed)
			}
		}

		close(releaseActive)
		cancelPending()
		pendingWG.Wait()
		if err := <-activeDone; err != nil {
			t.Fatalf("active handler failed after release: %v", err)
		}
	})

	t.Run("priority pending budget isolated from normal overflow", func(t *testing.T) {
		const (
			normalMsgID   = uint8(43)
			priorityMsgID = uint8(2)
			pendingCount  = 256
		)

		normalEntered := make(chan struct{}, 1)
		replEntered := make(chan struct{}, 1)
		releaseRepl := make(chan struct{})
		releaseNormal := make(chan struct{})

		srv, addr := startEchoServer(t, Config{
			MaxConcurrentHandlers:     1,
			MaxConcurrentReplHandlers: 1,
		}, func(ctx context.Context, msgID uint8, payload []byte) (uint8, []byte, error) {
			switch {
			case msgID == normalMsgID && string(payload) == "normal-block":
				normalEntered <- struct{}{}
				select {
				case <-releaseNormal:
					return msgID, payload, nil
				case <-ctx.Done():
					return 0, nil, ctx.Err()
				}
			case msgID == priorityMsgID && string(payload) == "repl-block":
				replEntered <- struct{}{}
				select {
				case <-releaseRepl:
					return msgID, payload, nil
				case <-ctx.Done():
					return 0, nil, ctx.Err()
				}
			default:
				return msgID, payload, nil
			}
		})

		cli := New(Config{ControlStreamsPerNode: 1})
		defer func() { _ = cli.Close() }()

		if _, resp, err := cli.Call(context.Background(), addr, priorityMsgID, []byte("warm")); err != nil || string(resp) != "warm" {
			t.Fatalf("warmup failed: err=%v resp=%q", err, resp)
		}

		// Saturate normal handler + all 256 normal pending slots.
		normalDone := make(chan error, 1)
		go func() {
			_, _, err := cli.Call(context.Background(), addr, normalMsgID, []byte("normal-block"))
			normalDone <- err
		}()
		select {
		case <-normalEntered:
		case <-time.After(3 * time.Second):
			t.Fatal("normal blocker never entered")
		}

		pendingCtx, cancelPending := context.WithCancel(context.Background())
		defer cancelPending()
		var pendingWG sync.WaitGroup
		for i := range pendingCount {
			pendingWG.Add(1)
			go func(n int) {
				defer pendingWG.Done()
				_, _, _ = cli.Call(pendingCtx, addr, normalMsgID, fmt.Appendf(nil, "np-%d", n))
			}(i)
		}
		waitForPendingCount(t, srv, pendingCount)

		// Occupy the single priority slot, then send a second priority request.
		// It must queue in replPending instead of being rejected by normal overflow.
		replBlockDone := make(chan error, 1)
		go func() {
			_, _, err := cli.Call(context.Background(), addr, priorityMsgID, []byte("repl-block"))
			replBlockDone <- err
		}()
		select {
		case <-replEntered:
		case <-time.After(3 * time.Second):
			t.Fatal("priority blocker never entered")
		}

		replQueuedDone := make(chan error, 1)
		go func() {
			_, resp, err := cli.Call(context.Background(), addr, priorityMsgID, []byte("repl-queued"))
			if err != nil {
				replQueuedDone <- err
				return
			}
			if string(resp) != "repl-queued" {
				replQueuedDone <- fmt.Errorf("unexpected resp %q", resp)
				return
			}
			replQueuedDone <- nil
		}()

		// Give repl-queued a moment to enqueue on replPending, then release repl-block.
		time.Sleep(25 * time.Millisecond)
		close(releaseRepl)

		if err := <-replBlockDone; err != nil {
			t.Fatalf("repl-block failed: %v", err)
		}
		select {
		case err := <-replQueuedDone:
			if err != nil {
				t.Fatalf("repl-queued failed despite isolated priority budget: %v", err)
			}
		case <-time.After(time.Second):
			t.Fatal("repl-queued timed out")
		}

		close(releaseNormal)
		cancelPending()
		pendingWG.Wait()
		if err := <-normalDone; err != nil {
			t.Fatalf("normal-block failed: %v", err)
		}
	})
}

func TestZeroBodyAndMultiChunkOverflowDrainCleanly(t *testing.T) {
	t.Run("zero-body overflow", func(t *testing.T) {
		const (
			normalMsgID  = uint8(44)
			pendingCount = 256
		)

		activeEntered := make(chan struct{}, 1)
		activeCanceled := make(chan struct{}, 1)

		srv, addr := startEchoServer(t, Config{
			MaxConcurrentHandlers: 1,
		}, func(ctx context.Context, msgID uint8, payload []byte) (uint8, []byte, error) {
			if msgID == normalMsgID && string(payload) == "block" {
				activeEntered <- struct{}{}
				<-ctx.Done()
				activeCanceled <- struct{}{}
				return 0, nil, ctx.Err()
			}
			return msgID, payload, nil
		})

		cli := New(Config{ControlStreamsPerNode: 1})
		defer func() { _ = cli.Close() }()

		if _, resp, err := cli.Call(context.Background(), addr, normalMsgID, []byte("warm")); err != nil || string(resp) != "warm" {
			t.Fatalf("warmup failed: err=%v resp=%q", err, resp)
		}

		activeCtx, cancelActive := context.WithCancel(context.Background())
		defer cancelActive()
		activeDone := make(chan error, 1)
		go func() {
			_, _, err := cli.Call(activeCtx, addr, normalMsgID, []byte("block"))
			activeDone <- err
		}()
		select {
		case <-activeEntered:
		case <-time.After(3 * time.Second):
			t.Fatal("active blocker never entered")
		}

		// Fill all 256 pending slots with zero-body requests.
		pendingCtx, cancelPending := context.WithCancel(context.Background())
		defer cancelPending()
		var pendingWG sync.WaitGroup
		for range pendingCount {
			pendingWG.Add(1)
			go func() {
				defer pendingWG.Done()
				_, _, _ = cli.Call(pendingCtx, addr, normalMsgID, nil)
			}()
		}
		waitForPendingCount(t, srv, pendingCount)

		// Overflow request with bodyLen == 0 must fail fast with ErrOverloaded
		// and must not block readLoop.
		start := time.Now()
		_, _, err := cli.Call(context.Background(), addr, normalMsgID, nil)
		if !errors.Is(err, ErrOverloaded) {
			t.Fatalf("zero-body overflow Call err = %v, want ErrOverloaded", err)
		}
		if elapsed := time.Since(start); elapsed > 200*time.Millisecond {
			t.Fatalf("zero-body overflow Call took %v, want <200ms", elapsed)
		}

		cancelStart := time.Now()
		cancelActive()
		select {
		case <-activeCanceled:
			if elapsed := time.Since(cancelStart); elapsed > 200*time.Millisecond {
				t.Fatalf("cancel behind zero-body overflow took %v, want <200ms", elapsed)
			}
		case <-time.After(time.Second):
			t.Fatal("flagCancel stalled behind zero-body overflow")
		}
		if err := <-activeDone; !errors.Is(err, context.Canceled) {
			t.Fatalf("active Call err = %v, want context.Canceled", err)
		}

		cancelPending()
		pendingWG.Wait()

		id, resp, err := cli.Call(context.Background(), addr, normalMsgID, []byte("healthy"))
		if err != nil {
			t.Fatalf("post-zero-body-overflow Call failed: %v", err)
		}
		if id != normalMsgID || string(resp) != "healthy" {
			t.Fatalf("post-zero-body-overflow response = (%d, %q)", id, resp)
		}
	})

	t.Run("multi-chunk overflow", func(t *testing.T) {
		const (
			normalBulkMsgID = uint8(45)
			replBulkMsgID   = uint8(1)
		)

		activeEntered := make(chan struct{}, 1)
		activeCanceled := make(chan struct{}, 1)
		var overflowExecuted atomic.Int32

		srv, addr := startEchoServer(t, Config{
			MaxConcurrentBulkHandlers: 1,
			MaxConcurrentReplHandlers: 2,
			BulkChunkThreshold:        1 << 20,
			BulkChunkSize:             1 << 20,
		}, func(ctx context.Context, msgID uint8, payload []byte) (uint8, []byte, error) {
			if msgID == normalBulkMsgID {
				if string(payload) == "bulk-block" {
					activeEntered <- struct{}{}
					<-ctx.Done()
					activeCanceled <- struct{}{}
					return 0, nil, ctx.Err()
				}
				if len(payload) == 5<<20 {
					overflowExecuted.Add(1)
				}
			}
			return msgID, payload, nil
		})

		cli := New(Config{
			BulkStreamsPerNode: 1,
			BulkChunkThreshold: 1 << 20,
			BulkChunkSize:      1 << 20,
		})
		defer func() { _ = cli.Close() }()

		if _, resp, err := cli.CallBulk(context.Background(), addr, normalBulkMsgID, []byte("warm")); err != nil || string(resp) != "warm" {
			t.Fatalf("warmup CallBulk failed: err=%v resp=%q", err, resp)
		}

		// 1. Occupy the single normal bulk handler slot.
		activeCtx, cancelActive := context.WithCancel(context.Background())
		defer cancelActive()
		activeDone := make(chan error, 1)
		go func() {
			_, _, err := cli.CallBulk(activeCtx, addr, normalBulkMsgID, []byte("bulk-block"))
			activeDone <- err
		}()
		select {
		case <-activeEntered:
		case <-time.After(3 * time.Second):
			t.Fatal("active bulk blocker never entered")
		}

		// 2. Queue one 10 MiB chunked request to exhaust the bulk pending byte budget
		// (maxPendingBytes = MaxBulkFrameBytes/4 = 10 MiB).
		pendingPayload := makePattern(10<<20, 7)
		pendingCtx, cancelPending := context.WithCancel(context.Background())
		defer cancelPending()
		pendingDone := make(chan error, 1)
		go func() {
			_, _, err := cli.CallBulk(pendingCtx, addr, normalBulkMsgID, pendingPayload)
			pendingDone <- err
		}()
		waitForPendingBytes(t, srv, len(pendingPayload))

		// 3. Send a 5 MiB multi-chunk overflow request (5 chunks of 1 MiB).
		// All chunks must be drained without invoking the handler and return ErrOverloaded.
		overflowPayload := makePattern(5<<20, 11)
		overflowCtx, cancelOverflow := context.WithTimeout(context.Background(), 2*time.Second)
		defer cancelOverflow()
		_, _, err := cli.CallBulk(overflowCtx, addr, normalBulkMsgID, overflowPayload)
		if !errors.Is(err, ErrOverloaded) {
			t.Fatalf("multi-chunk overflow CallBulk err = %v, want ErrOverloaded", err)
		}
		if got := overflowExecuted.Load(); got != 0 {
			t.Fatalf("overloaded multi-chunk handler ran %d times, want 0", got)
		}

		// 4. Priority bulk request right behind multi-chunk overflow must succeed promptly.
		replPayload := makePattern(2<<20, 19)
		pctx, pcancel := context.WithTimeout(context.Background(), time.Second)
		respID, resp, err := cli.CallBulk(pctx, addr, replBulkMsgID, replPayload)
		pcancel()
		if err != nil {
			t.Fatalf("priority bulk CallBulk behind multi-chunk overflow failed: %v", err)
		}
		if respID != replBulkMsgID || !bytes.Equal(resp, replPayload) {
			t.Fatalf("priority bulk mismatch: id=%d len=%d", respID, len(resp))
		}

		// 5. Cancel active blocker and queued request, then verify framing is intact.
		cancelStart := time.Now()
		cancelActive()
		select {
		case <-activeCanceled:
			if elapsed := time.Since(cancelStart); elapsed > 200*time.Millisecond {
				t.Fatalf("bulk active cancel took %v, want <200ms", elapsed)
			}
		case <-time.After(time.Second):
			t.Fatal("bulk flagCancel stalled behind multi-chunk overflow")
		}
		if err := <-activeDone; !errors.Is(err, context.Canceled) {
			t.Fatalf("active Call err = %v, want context.Canceled", err)
		}

		cancelPending()
		if err := <-pendingDone; err != nil && !errors.Is(err, context.Canceled) {
			t.Fatalf("pending CallBulk err = %v, want context.Canceled", err)
		}

		verifyPayload := makePattern(3<<20, 29)
		respID, resp, err = cli.CallBulk(context.Background(), addr, normalBulkMsgID, verifyPayload)
		if err != nil {
			t.Fatalf("post-overflow CallBulk failed: %v", err)
		}
		if respID != normalBulkMsgID || !bytes.Equal(resp, verifyPayload) {
			t.Fatalf("post-overflow CallBulk mismatch: id=%d len=%d", respID, len(resp))
		}
	})
}

func TestPipeInterleavedCancelDuringRejectedMultiChunk(t *testing.T) {
	const (
		normalBulkMsgID = uint8(46)
		activeReqID     = uint64(1)
		pendingReqID    = uint64(2)
		overflowReqID   = uint64(3)
		probeReqID      = uint64(4)
	)

	clientConn, serverConn := net.Pipe()
	defer func() { _ = clientConn.Close() }()
	defer func() { _ = serverConn.Close() }()

	cfg := (Config{
		MaxConcurrentBulkHandlers: 1,
		BulkChunkThreshold:        1 << 20,
		BulkChunkSize:             1 << 20,
		ReadTimeout:               2 * time.Second,
		WriteTimeout:              2 * time.Second,
	}).withDefaults()

	activeEntered := make(chan struct{}, 1)
	activeCanceled := make(chan struct{}, 1)

	var (
		stats transportStats
		wg    sync.WaitGroup
	)
	ss := newServerStream(
		serverConn,
		laneBulk,
		HandshakeInfo{Version: DefaultProtocolVersion, Capabilities: DefaultCapabilities},
		cfg,
		&stats,
		func(ctx context.Context, msgID uint8, payload []byte) (uint8, []byte, error) {
			if string(payload) == "active" {
				activeEntered <- struct{}{}
				<-ctx.Done()
				activeCanceled <- struct{}{}
				return 0, nil, ctx.Err()
			}
			return msgID, payload, nil
		},
		make(chan struct{}, 1),
		make(chan struct{}, 1),
		nil,
		nil,
		nil,
		nil,
		nil,
		&wg,
	)
	defer func() {
		ss.closeStream()
		_ = clientConn.Close()
		wg.Wait()
	}()

	writeFrame := func(msgID uint8, reqID uint64, flags uint8, body []byte) {
		t.Helper()
		hdr := make([]byte, frameHeaderSize)
		encodeFrameHeader(hdr, len(body), msgID, reqID, flags)
		if _, err := clientConn.Write(hdr); err != nil {
			t.Fatalf("write header reqID=%d: %v", reqID, err)
		}
		if len(body) > 0 {
			if _, err := clientConn.Write(body); err != nil {
				t.Fatalf("write body reqID=%d: %v", reqID, err)
			}
		}
	}

	readResp := func() (uint8, uint64, uint8, []byte) {
		t.Helper()
		_ = clientConn.SetReadDeadline(time.Now().Add(2 * time.Second))
		defer func() { _ = clientConn.SetReadDeadline(time.Time{}) }()
		var hdr [frameHeaderSize]byte
		if _, err := io.ReadFull(clientConn, hdr[:]); err != nil {
			t.Fatalf("read response header: %v", err)
		}
		frameLen := binary.BigEndian.Uint32(hdr[0:4])
		msgID := hdr[4]
		reqID := binary.BigEndian.Uint64(hdr[5:13])
		flags := hdr[13]
		body := make([]byte, int(frameLen)-frameMetaSize)
		if len(body) > 0 {
			if _, err := io.ReadFull(clientConn, body); err != nil {
				t.Fatalf("read response body: %v", err)
			}
		}
		return msgID, reqID, flags, body
	}

	// 1. Occupy the single handler slot.
	writeFrame(normalBulkMsgID, activeReqID, 0, []byte("active"))
	select {
	case <-activeEntered:
	case <-time.After(time.Second):
		t.Fatal("active handler never entered")
	}

	// 2. Queue one large pending request that fills maxPendingBytes (10 MiB).
	writeFrame(normalBulkMsgID, pendingReqID, 0, bytes.Repeat([]byte("p"), 10<<20))
	deadline := time.Now().Add(2 * time.Second)
	for time.Now().Before(deadline) {
		ss.normalPending.mu.Lock()
		n := ss.normalPending.count
		ss.normalPending.mu.Unlock()
		if n == 1 {
			break
		}
		time.Sleep(time.Millisecond)
	}

	// 3. Send chunk 1 of a 2-chunk overloaded request (totalSize = 2 MiB).
	chunk1 := make([]byte, chunkHintSize+(1<<20))
	binary.BigEndian.PutUint32(chunk1[:chunkHintSize], uint32(2<<20))
	writeFrame(normalBulkMsgID, overflowReqID, flagChunk, chunk1)

	// 4. Interleave a flagCancel for activeReqID BEFORE chunk 2 arrives.
	// readLoop must have discarded chunk 1 without blocking and must process
	// flagCancel immediately.
	cancelStart := time.Now()
	writeFrame(normalBulkMsgID, activeReqID, flagCancel, nil)
	select {
	case <-activeCanceled:
		if elapsed := time.Since(cancelStart); elapsed > 200*time.Millisecond {
			t.Fatalf("interleaved cancel took %v, want <200ms", elapsed)
		}
	case <-time.After(time.Second):
		t.Fatal("interleaved flagCancel stalled during rejected multi-chunk request")
	}

	// Also cancel pendingReqID so the slot frees cleanly.
	writeFrame(normalBulkMsgID, pendingReqID, flagCancel, nil)

	// 5. Send chunk 2 (flagFinalChunk) of the rejected request and a subsequent
	// valid request. Expect ErrOverloaded for overflowReqID and echo for probeReqID.
	chunk2 := make([]byte, 1<<20)
	writeFrame(normalBulkMsgID, overflowReqID, flagChunk|flagFinalChunk, chunk2)
	writeFrame(normalBulkMsgID, probeReqID, 0, []byte("probe-ok"))

	gotOverload := false
	gotProbe := false
	for !gotOverload || !gotProbe {
		_, reqID, flags, body := readResp()
		switch reqID {
		case overflowReqID:
			if flags&(flagResponse|flagError) != (flagResponse | flagError) {
				t.Fatalf("overflow flags = %#x, want flagResponse|flagError", flags)
			}
			if err := decodeRemoteError(body); !errors.Is(err, ErrOverloaded) {
				t.Fatalf("overflow decoded error = %v, want ErrOverloaded", err)
			}
			gotOverload = true
		case probeReqID:
			if flags&flagError != 0 || string(body) != "probe-ok" {
				t.Fatalf("probe response = (flags=%#x, body=%q), want ok 'probe-ok'", flags, body)
			}
			gotProbe = true
		}
	}
}

// writeGatedConn wraps a net.Conn so tests can pause Write calls (simulating
// TCP send backpressure) while Read continues draining incoming frames.
type writeGatedConn struct {
	net.Conn
	mu     sync.Mutex
	paused bool
	resume chan struct{}
	closed chan struct{}
}

func newWriteGatedConn(c net.Conn) *writeGatedConn {
	return &writeGatedConn{
		Conn:   c,
		closed: make(chan struct{}),
	}
}

func (g *writeGatedConn) PauseWrites() {
	g.mu.Lock()
	if !g.paused {
		g.paused = true
		g.resume = make(chan struct{})
	}
	g.mu.Unlock()
}

func (g *writeGatedConn) ResumeWrites() {
	g.mu.Lock()
	if g.paused {
		g.paused = false
		close(g.resume)
		g.resume = nil
	}
	g.mu.Unlock()
}

func (g *writeGatedConn) Write(p []byte) (int, error) {
	for {
		g.mu.Lock()
		ch := g.resume
		g.mu.Unlock()
		if ch == nil {
			break
		}
		select {
		case <-ch:
		case <-g.closed:
			return 0, net.ErrClosed
		}
	}
	return g.Conn.Write(p)
}

func (g *writeGatedConn) Close() error {
	g.mu.Lock()
	select {
	case <-g.closed:
	default:
		close(g.closed)
	}
	g.mu.Unlock()
	return g.Conn.Close()
}

func startGatedServer(t *testing.T, cfg Config, handler Handler) (*Transport, string, <-chan *writeGatedConn) {
	t.Helper()
	srv := New(cfg)
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatalf("net.Listen: %v", err)
	}
	accepted := make(chan *writeGatedConn, 4)
	var acceptWG sync.WaitGroup
	acceptWG.Add(1)
	go func() {
		defer acceptWG.Done()
		for {
			c, err := ln.Accept()
			if err != nil {
				return
			}
			gc := newWriteGatedConn(c)
			select {
			case accepted <- gc:
			default:
			}
			srv.wg.Add(1)
			go func() {
				defer srv.wg.Done()
				srv.handleAcceptedConn(gc, handler)
			}()
		}
	}()
	t.Cleanup(func() {
		_ = ln.Close()
		acceptWG.Wait()
		_ = srv.Close()
	})
	return srv, ln.Addr().String(), accepted
}

func singleServerStream(t *testing.T, srv *Transport) *serverStream {
	t.Helper()
	srv.srvMu.Lock()
	defer srv.srvMu.Unlock()
	for ss := range srv.srvStreams {
		return ss
	}
	t.Fatal("expected an active serverStream")
	return nil
}

func TestOverloadBurstBeyond256DoesNotDropReplies(t *testing.T) {
	const (
		normalMsgID  = uint8(47)
		pendingCount = 256
		burstCount   = 450
	)

	activeEntered := make(chan struct{}, 1)
	releaseActive := make(chan struct{})

	srv, addr, accepted := startGatedServer(t, Config{
		MaxConcurrentHandlers: 1,
		WriteTimeout:          10 * time.Second,
	}, func(ctx context.Context, msgID uint8, payload []byte) (uint8, []byte, error) {
		if msgID == normalMsgID && string(payload) == "active-blocker" {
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

	cli := New(Config{
		ControlStreamsPerNode: 1,
		ReadTimeout:           5 * time.Second,
	})
	defer func() { _ = cli.Close() }()

	if _, resp, err := cli.Call(context.Background(), addr, normalMsgID, []byte("warm")); err != nil || string(resp) != "warm" {
		t.Fatalf("warmup Call failed: err=%v resp=%q", err, resp)
	}
	gc := <-accepted
	ss := singleServerStream(t, srv)

	// 1. Occupy the single normal handler slot and all 256 pending slots.
	activeDone := make(chan error, 1)
	go func() {
		_, _, err := cli.Call(context.Background(), addr, normalMsgID, []byte("active-blocker"))
		activeDone <- err
	}()
	select {
	case <-activeEntered:
	case <-time.After(3 * time.Second):
		t.Fatal("active blocker never entered handler")
	}

	pendingCtx, cancelPending := context.WithCancel(context.Background())
	defer cancelPending()
	var pendingWG sync.WaitGroup
	for i := range pendingCount {
		pendingWG.Add(1)
		go func(n int) {
			defer pendingWG.Done()
			_, _, _ = cli.Call(pendingCtx, addr, normalMsgID, fmt.Appendf(nil, "pending-%d", n))
		}(i)
	}
	waitForPendingCount(t, srv, pendingCount)

	// Drain any baseline deltas before the overflow burst.
	_ = srv.DrainMetricDeltas()

	// 2. Backpressure server writes so overload replies accumulate well past
	// 256 in the server stream's overload queue before writeLoop can flush.
	gc.PauseWrites()
	defer gc.ResumeWrites()

	burstCtx, cancelBurst := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancelBurst()

	errs := make([]error, burstCount)
	var burstWG sync.WaitGroup
	for i := range burstCount {
		burstWG.Add(1)
		go func(idx int) {
			defer burstWG.Done()
			_, _, errs[idx] = cli.Call(burstCtx, addr, normalMsgID, fmt.Appendf(nil, "burst-%d", idx))
		}(i)
	}

	// Wait until all burstCount requests have been read and rejected while
	// server writes are still paused.
	deadline := time.Now().Add(3 * time.Second)
	for time.Now().Before(deadline) {
		if srv.MetricsSnapshot().Overloaded >= burstCount {
			break
		}
		time.Sleep(2 * time.Millisecond)
	}
	if got := srv.MetricsSnapshot().Overloaded; got < burstCount {
		t.Fatalf("server Overloaded while paused = %d, want >= %d", got, burstCount)
	}

	ss.overload.mu.Lock()
	queued := len(ss.overload.q) - ss.overload.head
	ss.overload.mu.Unlock()
	if queued <= 256 {
		t.Fatalf("expected >256 replies buffered in overload queue while writeLoop paused, got %d", queued)
	}

	// 3. Release write backpressure and verify EVERY caller gets ErrOverloaded.
	gc.ResumeWrites()
	burstWG.Wait()

	for i, err := range errs {
		if !errors.Is(err, ErrOverloaded) {
			t.Fatalf("burst caller %d err = %v, want ErrOverloaded", i, err)
		}
	}

	delta := srv.DrainMetricDeltas()
	if delta.Overloaded < burstCount {
		t.Fatalf("DrainMetricDeltas().Overloaded = %d, want >= %d", delta.Overloaded, burstCount)
	}
	if again := srv.DrainMetricDeltas(); again.Overloaded != 0 {
		t.Fatalf("second DrainMetricDeltas().Overloaded = %d, want 0", again.Overloaded)
	}
	if snap := srv.MetricsSnapshot(); snap.Overloaded < burstCount {
		t.Fatalf("MetricsSnapshot().Overloaded = %d, want >= %d", snap.Overloaded, burstCount)
	}

	// 4. Clean up and verify the stream remains healthy after draining the burst.
	close(releaseActive)
	cancelPending()
	pendingWG.Wait()
	if err := <-activeDone; err != nil {
		t.Fatalf("active blocker err = %v, want nil", err)
	}

	id, resp, err := cli.Call(context.Background(), addr, normalMsgID, []byte("after-burst"))
	if err != nil {
		t.Fatalf("post-burst Call failed: %v", err)
	}
	if id != normalMsgID || string(resp) != "after-burst" {
		t.Fatalf("post-burst response = (%d, %q), want (%d, %q)", id, resp, normalMsgID, "after-burst")
	}
}

func TestOverloadQueueCapFailsStreamInsteadOfSilentDrop(t *testing.T) {
	t.Run("waiting callers fail fast instead of hanging", func(t *testing.T) {
		const (
			normalMsgID  = uint8(48)
			pendingCount = 256
			smallCap     = 64
			burstCount   = 200
		)

		activeEntered := make(chan struct{}, 1)
		srv, addr, accepted := startGatedServer(t, Config{
			MaxConcurrentHandlers: 1,
			WriteTimeout:          10 * time.Second,
		}, func(ctx context.Context, msgID uint8, payload []byte) (uint8, []byte, error) {
			if msgID == normalMsgID && string(payload) == "active-blocker" {
				activeEntered <- struct{}{}
				<-ctx.Done()
				return 0, nil, ctx.Err()
			}
			return msgID, payload, nil
		})

		cli := New(Config{
			ControlStreamsPerNode: 1,
			ReadTimeout:           5 * time.Second,
		})
		defer func() { _ = cli.Close() }()

		if _, resp, err := cli.Call(context.Background(), addr, normalMsgID, []byte("warm")); err != nil || string(resp) != "warm" {
			t.Fatalf("warmup Call failed: err=%v resp=%q", err, resp)
		}
		gc := <-accepted
		ss := singleServerStream(t, srv)

		cli.peersMu.RLock()
		cs := cli.peers[addr].control[0].stream.Load()
		cli.peersMu.RUnlock()
		if cs == nil {
			t.Fatal("expected active control clientStream")
		}

		ss.overload.mu.Lock()
		if ss.overload.cap != maxOverloadQueue {
			got := ss.overload.cap
			ss.overload.mu.Unlock()
			t.Fatalf("default overload cap = %d, want %d", got, maxOverloadQueue)
		}
		ss.overload.cap = smallCap
		ss.overload.mu.Unlock()

		// Saturate active slot and all pending slots.
		activeCtx, cancelActive := context.WithCancel(context.Background())
		defer cancelActive()
		activeDone := make(chan error, 1)
		go func() {
			_, _, err := cli.Call(activeCtx, addr, normalMsgID, []byte("active-blocker"))
			activeDone <- err
		}()
		select {
		case <-activeEntered:
		case <-time.After(3 * time.Second):
			t.Fatal("active blocker never entered handler")
		}

		pendingCtx, cancelPending := context.WithCancel(context.Background())
		defer cancelPending()
		var pendingWG sync.WaitGroup
		for i := range pendingCount {
			pendingWG.Add(1)
			go func(n int) {
				defer pendingWG.Done()
				_, _, _, _, _ = cs.call(pendingCtx, normalMsgID, fmt.Appendf(nil, "pending-%d", n), false, nil)
			}(i)
		}
		waitForPendingCount(t, srv, pendingCount)

		// Pause writes so the overload queue hits its hard cap and triggers
		// ss.fail(ErrStreamBroken) instead of silently dropping replies.
		gc.PauseWrites()
		defer gc.ResumeWrites()

		burstCtx, cancelBurst := context.WithTimeout(context.Background(), 5*time.Second)
		defer cancelBurst()

		errs := make([]error, burstCount)
		var burstWG sync.WaitGroup
		start := time.Now()
		for i := range burstCount {
			burstWG.Add(1)
			go func(idx int) {
				defer burstWG.Done()
				_, _, _, _, errs[idx] = cs.call(burstCtx, normalMsgID, fmt.Appendf(nil, "cap-%d", idx), false, nil)
			}(i)
		}

		select {
		case <-ss.closed:
		case <-time.After(3 * time.Second):
			t.Fatal("serverStream did not fail when overload queue exceeded cap")
		}

		burstWG.Wait()
		if elapsed := time.Since(start); elapsed > 3*time.Second {
			t.Fatalf("burst callers took %v to unblock after cap failure", elapsed)
		}

		var brokenCount int
		for i, err := range errs {
			if errors.Is(err, context.DeadlineExceeded) {
				t.Fatalf("caller %d hung until timeout instead of failing fast: %v", i, err)
			}
			if errors.Is(err, ErrStreamBroken) {
				brokenCount++
			} else if !errors.Is(err, ErrOverloaded) {
				t.Fatalf("caller %d unexpected err = %v, want ErrStreamBroken or ErrOverloaded", i, err)
			}
		}
		if brokenCount == 0 {
			t.Fatalf("expected callers to observe ErrStreamBroken after overload queue cap exceeded")
		}

		cancelActive()
		cancelPending()
		pendingWG.Wait()
		if err := <-activeDone; err == nil {
			t.Fatal("expected active blocker to return an error after stream failure")
		}
	})

	t.Run("default maxOverloadQueue cap fails stalled pipe stream", func(t *testing.T) {
		const (
			normalMsgID  = uint8(49)
			pendingCount = 256
		)

		clientConn, serverConn := net.Pipe()
		defer func() { _ = clientConn.Close() }()
		defer func() { _ = serverConn.Close() }()

		cfg := (Config{
			MaxConcurrentHandlers: 1,
			ReadTimeout:           5 * time.Second,
			WriteTimeout:          5 * time.Second,
		}).withDefaults()

		activeEntered := make(chan struct{}, 1)
		var (
			stats transportStats
			wg    sync.WaitGroup
		)
		ss := newServerStream(
			serverConn,
			laneControl,
			HandshakeInfo{Version: DefaultProtocolVersion, Capabilities: DefaultCapabilities},
			cfg,
			&stats,
			func(ctx context.Context, msgID uint8, payload []byte) (uint8, []byte, error) {
				if string(payload) == "active" {
					activeEntered <- struct{}{}
					<-ctx.Done()
					return 0, nil, ctx.Err()
				}
				return msgID, payload, nil
			},
			make(chan struct{}, 1),
			make(chan struct{}, 1),
			nil,
			nil,
			nil,
			nil,
			nil,
			&wg,
		)
		defer func() {
			ss.closeStream()
			_ = clientConn.Close()
			wg.Wait()
		}()

		var reqID uint64
		writeBatch := func(n int, body []byte) error {
			frameLen := frameHeaderSize + len(body)
			buf := make([]byte, n*frameLen)
			for i := range n {
				reqID++
				off := i * frameLen
				encodeFrameHeader(buf[off:], len(body), normalMsgID, reqID, 0)
				copy(buf[off+frameHeaderSize:], body)
			}
			_, err := clientConn.Write(buf)
			return err
		}

		if err := writeBatch(1, []byte("active")); err != nil {
			t.Fatalf("write active: %v", err)
		}
		select {
		case <-activeEntered:
		case <-time.After(2 * time.Second):
			t.Fatal("active handler never entered")
		}

		if err := writeBatch(pendingCount, nil); err != nil {
			t.Fatalf("write pending batch: %v", err)
		}
		deadline := time.Now().Add(2 * time.Second)
		for time.Now().Before(deadline) {
			ss.normalPending.mu.Lock()
			n := ss.normalPending.count
			ss.normalPending.mu.Unlock()
			if n >= pendingCount {
				break
			}
			time.Sleep(time.Millisecond)
		}

		// Never read from clientConn so writeLoop blocks once its 64 KiB
		// bufio.Writer fills (~1820 replies). Sending more than maxOverloadQueue
		// additional overflow frames must fail the stream cleanly.
		writeErrCh := make(chan error, 1)
		go func() {
			const batchSize = 256
			const maxBatches = (maxOverloadQueue + 4096) / batchSize
			for range maxBatches {
				if err := writeBatch(batchSize, nil); err != nil {
					writeErrCh <- err
					return
				}
			}
			writeErrCh <- nil
		}()

		select {
		case <-ss.closed:
		case <-time.After(5 * time.Second):
			t.Fatal("serverStream did not close after exceeding default maxOverloadQueue")
		}
		if err := <-writeErrCh; err == nil {
			t.Fatal("expected client pipe write to fail once serverStream closed on cap overflow")
		}
		if got := stats.overloaded.Load(); got <= maxOverloadQueue {
			t.Fatalf("stats.overloaded = %d, want > %d", got, maxOverloadQueue)
		}
	})
}

func TestRejectedChunksCapFailsStreamCleanly(t *testing.T) {
	t.Run("readNextMessage returns ErrFrameTooLarge at cap+1", func(t *testing.T) {
		const (
			normalBulkMsgID = uint8(47)
			totalSize       = 64
			firstDataLen    = 16
		)

		clientConn, serverConn := net.Pipe()
		defer func() { _ = clientConn.Close() }()
		defer func() { _ = serverConn.Close() }()

		var stats transportStats
		cfg := (Config{
			ReadTimeout:  2 * time.Second,
			WriteTimeout: 2 * time.Second,
		}).withDefaults()
		sb := newStreamBase(serverConn, laneBulk, HandshakeInfo{Version: DefaultProtocolVersion, Capabilities: DefaultCapabilities}, cfg, &stats, true)

		// Build a non-final first chunk frame: [4B totalSize][firstDataLen bytes].
		chunkBody := make([]byte, chunkHintSize+firstDataLen)
		binary.BigEndian.PutUint32(chunkBody[:chunkHintSize], totalSize)

		writeDone := make(chan struct{})
		go func() {
			defer close(writeDone)
			var hdr [frameHeaderSize]byte
			for i := range maxRejectedChunks + 1 {
				reqID := uint64(i + 1)
				encodeFrameHeader(hdr[:], len(chunkBody), normalBulkMsgID, reqID, flagChunk)
				if _, err := clientConn.Write(hdr[:]); err != nil {
					return
				}
				if _, err := clientConn.Write(chunkBody); err != nil {
					return
				}
			}
		}()

		reassembly := make(map[uint64]*reassemblyEntry)
		rejectedChunks := make(map[uint64]rejectedChunk)
		reassemblyBytes := 0
		_, _, _, _, _, _, _, err := sb.readNextMessage(
			reassembly,
			&reassemblyBytes,
			rejectedChunks,
			false,
			func(uint8, int) bool { return false },
			nil,
		)
		if !errors.Is(err, ErrFrameTooLarge) {
			t.Fatalf("readNextMessage err = %v, want ErrFrameTooLarge", err)
		}
		if len(rejectedChunks) != maxRejectedChunks {
			t.Fatalf("len(rejectedChunks) = %d, want %d", len(rejectedChunks), maxRejectedChunks)
		}
		_ = serverConn.Close()
		_ = clientConn.Close()
		<-writeDone
	})

	t.Run("serverStream fails cleanly at cap+1 without hang or leak", func(t *testing.T) {
		const (
			normalBulkMsgID = uint8(48)
			activeReqID     = uint64(1)
			pendingReqID    = uint64(2)
			firstRejectID   = uint64(100)
			totalSize       = 64
			firstDataLen    = 16
		)

		clientConn, serverConn := net.Pipe()
		defer func() { _ = clientConn.Close() }()
		defer func() { _ = serverConn.Close() }()

		cfg := (Config{
			MaxConcurrentBulkHandlers: 1,
			BulkChunkThreshold:        1 << 20,
			BulkChunkSize:             1 << 20,
			ReadTimeout:               2 * time.Second,
			WriteTimeout:              2 * time.Second,
		}).withDefaults()

		activeEntered := make(chan struct{}, 1)
		activeCanceled := make(chan struct{}, 1)

		var (
			stats transportStats
			wg    sync.WaitGroup
		)
		ss := newServerStream(
			serverConn,
			laneBulk,
			HandshakeInfo{Version: DefaultProtocolVersion, Capabilities: DefaultCapabilities},
			cfg,
			&stats,
			func(ctx context.Context, msgID uint8, payload []byte) (uint8, []byte, error) {
				if string(payload) == "active" {
					activeEntered <- struct{}{}
					<-ctx.Done()
					activeCanceled <- struct{}{}
					return 0, nil, ctx.Err()
				}
				return msgID, payload, nil
			},
			make(chan struct{}, 1),
			make(chan struct{}, 1),
			nil,
			nil,
			nil,
			nil,
			nil,
			&wg,
		)
		defer func() {
			ss.closeStream()
			_ = clientConn.Close()
			wg.Wait()
		}()

		writeFrame := func(msgID uint8, reqID uint64, flags uint8, body []byte) error {
			var hdr [frameHeaderSize]byte
			encodeFrameHeader(hdr[:], len(body), msgID, reqID, flags)
			if _, err := clientConn.Write(hdr[:]); err != nil {
				return err
			}
			if len(body) > 0 {
				if _, err := clientConn.Write(body); err != nil {
					return err
				}
			}
			return nil
		}

		// 1. Saturate the single bulk handler slot.
		if err := writeFrame(normalBulkMsgID, activeReqID, 0, []byte("active")); err != nil {
			t.Fatalf("write active frame: %v", err)
		}
		select {
		case <-activeEntered:
		case <-time.After(2 * time.Second):
			t.Fatal("active handler never entered")
		}

		// 2. Fill the bulk pending byte budget (maxPendingBytes = MaxBulkFrameBytes/4 = 10 MiB)
		// so every subsequent normal request is rejected by canAcceptRequest.
		if err := writeFrame(normalBulkMsgID, pendingReqID, 0, bytes.Repeat([]byte("p"), 10<<20)); err != nil {
			t.Fatalf("write pending frame: %v", err)
		}
		deadline := time.Now().Add(2 * time.Second)
		for time.Now().Before(deadline) {
			ss.normalPending.mu.Lock()
			n := ss.normalPending.count
			ss.normalPending.mu.Unlock()
			if n >= 1 {
				break
			}
			time.Sleep(time.Millisecond)
		}

		// 3. Send maxRejectedChunks (1024) distinct non-final chunk frames.
		// All 1024 fit within the cap and leave the stream open.
		chunkBody := make([]byte, chunkHintSize+firstDataLen)
		binary.BigEndian.PutUint32(chunkBody[:chunkHintSize], totalSize)
		for i := range maxRejectedChunks {
			if err := writeFrame(normalBulkMsgID, firstRejectID+uint64(i), flagChunk, chunkBody); err != nil {
				t.Fatalf("write rejected chunk %d/%d: %v", i+1, maxRejectedChunks, err)
			}
		}
		select {
		case <-ss.closed:
			t.Fatalf("serverStream closed prematurely at %d rejected chunks (cap=%d)", maxRejectedChunks, maxRejectedChunks)
		default:
		}

		// 4. Send the 1025th distinct non-final chunk. readLoop must hit
		// maxRejectedChunks, fail the stream cleanly with ErrFrameTooLarge,
		// cancel the active handler, and close the connection.
		writeCapDone := make(chan struct{})
		go func() {
			defer close(writeCapDone)
			_ = writeFrame(normalBulkMsgID, firstRejectID+uint64(maxRejectedChunks), flagChunk, chunkBody)
		}()

		select {
		case <-ss.closed:
		case <-time.After(2 * time.Second):
			t.Fatal("serverStream did not close after exceeding maxRejectedChunks")
		}
		select {
		case <-activeCanceled:
		case <-time.After(2 * time.Second):
			t.Fatal("active handler was not canceled when stream failed on rejectedChunks cap")
		}
		if stats.errors.Load() == 0 {
			t.Fatal("expected stats.errors > 0 on rejectedChunks cap overflow")
		}

		// Closing the client side unblocks any partial pipe write and verifies
		// all stream goroutines exit cleanly.
		_ = clientConn.Close()
		<-writeCapDone

		done := make(chan struct{})
		go func() {
			wg.Wait()
			close(done)
		}()
		select {
		case <-done:
		case <-time.After(2 * time.Second):
			t.Fatal("serverStream goroutines did not exit cleanly after rejectedChunks cap failure")
		}
	})
}
