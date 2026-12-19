package tcp

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"runtime"
	"sync"
	"testing"
	"time"
)

const (
	poolTestMsgPark  uint8 = 40
	poolTestMsgEcho  uint8 = 41
	poolTestMsgOuter uint8 = 42
	// poolTestMsgCoord uses the coordinator semaphore, so it is admitted while
	// the control semaphore is full.
	poolTestMsgCoord uint8 = 64
)

func waitWorkers(t *testing.T, p *handlerPool, want int32) {
	t.Helper()
	deadline := time.Now().Add(5 * time.Second)
	for time.Now().Before(deadline) {
		if p.workers.Load() == want {
			return
		}
		time.Sleep(5 * time.Millisecond)
	}
	t.Fatalf("pool workers = %d, want %d", p.workers.Load(), want)
}

// TestHandlerPoolOverflowWhenAllWorkersParked parks every pool worker in a
// long handler, like a long-poll claim, and checks that new requests still run.
func TestHandlerPoolOverflowWhenAllWorkersParked(t *testing.T) {
	const workers = 2
	release := make(chan struct{})
	parked := make(chan struct{}, 64)
	srv, addr := startEchoServer(t, Config{
		MaxConcurrentHandlers: workers,
	}, func(ctx context.Context, msgID uint8, payload []byte) (uint8, []byte, error) {
		if msgID == poolTestMsgPark || bytes.Equal(payload, []byte("park")) {
			parked <- struct{}{}
			select {
			case <-release:
			case <-ctx.Done():
				return 0, nil, ctx.Err()
			}
		}
		return msgID, payload, nil
	})
	defer close(release)

	cli := New(Config{
		ControlStreamsPerNode: 1,
	})
	defer func() { _ = cli.Close() }()

	parkDone := make(chan error, workers+4)
	for range workers {
		go func() {
			_, _, err := cli.Call(context.Background(), addr, poolTestMsgPark, nil)
			parkDone <- err
		}()
	}
	for range workers {
		select {
		case <-parked:
		case <-time.After(5 * time.Second):
			t.Fatal("parked handler never started")
		}
	}
	if got := srv.handlers.workers.Load(); got != workers {
		t.Fatalf("pool workers = %d, want %d", got, workers)
	}

	// coordinator requests have their own semaphore, so only the pool can
	// stop them.  four of them also park, then one more must still be served.
	for range 4 {
		go func() {
			_, _, err := cli.Call(context.Background(), addr, poolTestMsgCoord, []byte("park"))
			parkDone <- err
		}()
	}
	for range 4 {
		select {
		case <-parked:
		case <-time.After(5 * time.Second):
			t.Fatal("overflow request never started while all workers were parked")
		}
	}

	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	id, body, err := cli.Call(ctx, addr, poolTestMsgCoord, []byte("ping"))
	if err != nil {
		t.Fatalf("overflow call: %v", err)
	}
	if id != poolTestMsgCoord || string(body) != "ping" {
		t.Fatalf("overflow reply id=%d body=%q", id, body)
	}
	if got := srv.handlers.workers.Load(); got != workers {
		t.Fatalf("pool workers = %d after overflow, want cap %d", got, workers)
	}
}

// TestHandlerPoolNestedRequestCompletes runs a handler that calls back into
// the same transport and waits for that inner request while it uses the only
// worker.
func TestHandlerPoolNestedRequestCompletes(t *testing.T) {
	var (
		cli  *Transport
		addr string
	)
	srv, addr := startEchoServer(t, Config{
		MaxConcurrentHandlers: 1,
	}, func(ctx context.Context, msgID uint8, payload []byte) (uint8, []byte, error) {
		switch msgID {
		case poolTestMsgOuter:
			// the inner call is a coordinator message, so it does not wait
			// on the control semaphore that the outer request uses.
			_, inner, err := cli.Call(ctx, addr, poolTestMsgCoord, []byte("inner"))
			if err != nil {
				return 0, nil, err
			}
			return msgID, append([]byte("outer:"), inner...), nil
		default:
			return msgID, payload, nil
		}
	})
	cli = New(Config{
		ControlStreamsPerNode: 1,
	})
	defer func() { _ = cli.Close() }()

	for i := range 20 {
		ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		_, body, err := cli.Call(ctx, addr, poolTestMsgOuter, nil)
		cancel()
		if err != nil {
			t.Fatalf("outer call %d: %v", i, err)
		}
		if string(body) != "outer:inner" {
			t.Fatalf("outer call %d body=%q", i, body)
		}
	}
	if got := srv.handlers.workers.Load(); got != 1 {
		t.Fatalf("pool workers = %d, want 1", got)
	}
}

// TestHandlerPoolCloseStopsWorkers checks that Transport.Close leaves no
// pool worker or handler goroutine behind.
func TestHandlerPoolCloseStopsWorkers(t *testing.T) {
	runtime.GC()
	time.Sleep(30 * time.Millisecond)
	base := runtime.NumGoroutine()

	srv := New(Config{
		MaxConcurrentHandlers: 64,
	})
	addr, err := srv.Listen("127.0.0.1:0", func(ctx context.Context, msgID uint8, payload []byte) (uint8, []byte, error) {
		return msgID, payload, nil
	})
	if err != nil {
		t.Fatalf("Listen: %v", err)
	}
	cli := New(Config{})

	var wg sync.WaitGroup
	errCh := make(chan error, 32)
	for range 32 {
		wg.Add(1)
		go func() {
			defer wg.Done()
			for range 50 {
				if _, _, err := cli.Call(context.Background(), addr, poolTestMsgEcho, []byte("x")); err != nil {
					errCh <- err
					return
				}
			}
		}()
	}
	wg.Wait()
	close(errCh)
	for err := range errCh {
		t.Fatalf("call: %v", err)
	}
	if srv.handlers.workers.Load() == 0 {
		t.Fatal("no idle pool workers after load")
	}

	_ = cli.Close()
	_ = srv.Close()
	if got := srv.handlers.workers.Load(); got != 0 {
		t.Fatalf("pool workers = %d after Close, want 0", got)
	}

	deadline := time.Now().Add(3 * time.Second)
	for time.Now().Before(deadline) {
		if runtime.NumGoroutine() <= base+2 {
			return
		}
		time.Sleep(10 * time.Millisecond)
	}
	buf := make([]byte, 1<<20)
	n := runtime.Stack(buf, true)
	t.Fatalf("goroutine leak: base=%d now=%d\n%s", base, runtime.NumGoroutine(), buf[:n])
}

// TestHandlerPoolPanicCrashesProcess checks that a handler panic on a reused
// worker still kills the process.  the test runs itself in a child process.
func TestHandlerPoolPanicCrashesProcess(t *testing.T) {
	if os.Getenv("TCP_POOL_PANIC_CHILD") == "1" {
		runPanicChild()
		return
	}
	cmd := exec.Command(os.Args[0], "-test.run=^TestHandlerPoolPanicCrashesProcess$", "-test.count=1")
	cmd.Env = append(os.Environ(), "TCP_POOL_PANIC_CHILD=1")
	out, err := cmd.CombinedOutput()
	var exitErr *exec.ExitError
	if !errors.As(err, &exitErr) || exitErr.ExitCode() == 0 {
		t.Fatalf("child did not crash: err=%v\n%s", err, out)
	}
	if !bytes.Contains(out, []byte("panic: tcp pool test handler panic")) {
		t.Fatalf("child output has no handler panic\n%s", out)
	}
	if !bytes.Contains(out, []byte("child reused worker")) {
		t.Fatalf("child did not reach the panic request on a reused worker\n%s", out)
	}
	if bytes.Contains(out, []byte("child survived panic")) {
		t.Fatalf("child survived the handler panic\n%s", out)
	}
}

func runPanicChild() {
	srv := New(Config{})
	addr, err := srv.Listen("127.0.0.1:0", func(ctx context.Context, msgID uint8, payload []byte) (uint8, []byte, error) {
		if msgID == poolTestMsgPark {
			panic("tcp pool test handler panic")
		}
		return msgID, payload, nil
	})
	if err != nil {
		fmt.Println("listen:", err)
		os.Exit(0)
	}
	cli := New(Config{
		ControlStreamsPerNode: 1,
	})
	if _, _, err := cli.Call(context.Background(), addr, poolTestMsgEcho, nil); err != nil {
		fmt.Println("warm call:", err)
		os.Exit(0)
	}
	deadline := time.Now().Add(5 * time.Second)
	for srv.handlers.workers.Load() != 1 && time.Now().Before(deadline) {
		time.Sleep(time.Millisecond)
	}
	// give the worker time to return to its idle wait.
	time.Sleep(50 * time.Millisecond)
	fmt.Println("child reused worker", srv.handlers.workers.Load())
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	_, _, _ = cli.Call(ctx, addr, poolTestMsgPark, nil)
	time.Sleep(500 * time.Millisecond)
	fmt.Println("child survived panic")
	os.Exit(0)
}

// TestHandlerPoolOrderingAndCancellation checks that requests on one stream
// still run at the same time and finish out of order, and that a cancelled
// request does not leave its cancelled context on the worker for the next
// request.
func TestHandlerPoolOrderingAndCancellation(t *testing.T) {
	slowStarted := make(chan struct{}, 1)
	releaseSlow := make(chan struct{})
	cancelStarted := make(chan struct{}, 1)
	cancelSeen := make(chan struct{}, 1)
	srv, addr := startEchoServer(t, Config{
		MaxConcurrentHandlers: 4,
	}, func(ctx context.Context, msgID uint8, payload []byte) (uint8, []byte, error) {
		switch string(payload) {
		case "slow":
			slowStarted <- struct{}{}
			<-releaseSlow
		case "cancel":
			cancelStarted <- struct{}{}
			<-ctx.Done()
			cancelSeen <- struct{}{}
			return 0, nil, ctx.Err()
		default:
			if err := ctx.Err(); err != nil {
				return 0, nil, fmt.Errorf("fresh request saw cancelled ctx: %w", err)
			}
		}
		return msgID, payload, nil
	})
	cli := New(Config{
		ControlStreamsPerNode: 1,
	})
	defer func() { _ = cli.Close() }()

	// warm the pool so the requests below run on reused workers.
	for range 10 {
		if _, _, err := cli.Call(context.Background(), addr, poolTestMsgEcho, []byte("warm")); err != nil {
			t.Fatalf("warm call: %v", err)
		}
	}
	if srv.handlers.workers.Load() == 0 {
		t.Fatal("no pool workers after warm up")
	}

	slowDone := make(chan error, 1)
	go func() {
		_, _, err := cli.Call(context.Background(), addr, poolTestMsgEcho, []byte("slow"))
		slowDone <- err
	}()
	<-slowStarted
	for i := range 20 {
		body := fmt.Appendf(nil, "fast-%d", i)
		_, got, err := cli.Call(context.Background(), addr, poolTestMsgEcho, body)
		if err != nil || !bytes.Equal(got, body) {
			t.Fatalf("fast call %d: body=%q err=%v", i, got, err)
		}
	}
	select {
	case err := <-slowDone:
		t.Fatalf("slow request finished before release: %v", err)
	default:
	}
	close(releaseSlow)
	if err := <-slowDone; err != nil {
		t.Fatalf("slow call: %v", err)
	}

	for i := range 5 {
		ctx, cancel := context.WithCancel(context.Background())
		errCh := make(chan error, 1)
		go func() {
			_, _, err := cli.Call(ctx, addr, poolTestMsgEcho, []byte("cancel"))
			errCh <- err
		}()
		<-cancelStarted
		cancel()
		if err := <-errCh; !errors.Is(err, context.Canceled) {
			t.Fatalf("cancelled call %d err=%v", i, err)
		}
		select {
		case <-cancelSeen:
		case <-time.After(5 * time.Second):
			t.Fatalf("handler %d never saw the cancel", i)
		}
		if _, _, err := cli.Call(context.Background(), addr, poolTestMsgEcho, []byte("after")); err != nil {
			t.Fatalf("call after cancel %d: %v", i, err)
		}
	}
}
