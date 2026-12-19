package tcp

import (
	"bufio"
	"bytes"
	"context"
	"errors"
	"sync"
	"sync/atomic"
	"testing"
)

func TestSmallFramePool_ServerReusesAndClientCopies(t *testing.T) {
	srv := New(Config{})
	addr, err := srv.Listen("127.0.0.1:0", func(ctx context.Context, msgID uint8, payload []byte) (uint8, []byte, error) {
		if cap(payload) != len(payload) {
			return 0, nil, errors.New("inbound payload slice cap must equal len")
		}
		// Echo payload directly; serverStream.enqueueMessage copies payload onto
		// the wire BEFORE defer releaseBulkRecv recycles the inbound buffer.
		return msgID, payload, nil
	})
	if err != nil {
		t.Fatalf("Listen: %v", err)
	}
	defer func() { _ = srv.Close() }()

	cli := New(Config{
		ControlStreamsPerNode: 2,
		BulkStreamsPerNode:    2,
	})
	defer func() { _ = cli.Close() }()

	ctx := context.Background()
	sizes := []int{64, 512, 2048, 8192, 32768, 65536}
	retained := make([][]byte, 0, len(sizes)*4)
	expected := make([][]byte, 0, len(sizes)*4)

	for round := 0; round < 4; round++ {
		for _, sz := range sizes {
			req := make([]byte, sz)
			for i := range req {
				req[i] = byte((i + round*31 + sz) & 0xff)
			}
			var (
				resp []byte
				err  error
			)
			if round%2 == 0 {
				_, resp, err = cli.Call(ctx, addr, 42, req)
			} else {
				_, resp, err = cli.CallBulk(ctx, addr, 42, req)
			}
			if err != nil {
				t.Fatalf("round=%d size=%d call: %v", round, sz, err)
			}
			retained = append(retained, resp)
			expected = append(expected, req)
		}
	}

	// Client Call() responses must remain intact across subsequent RPCs
	// (never corrupted by server-side pool reuse).
	for i := range retained {
		if !bytes.Equal(retained[i], expected[i]) {
			t.Fatalf("response %d (len=%d) mutated after subsequent RPCs", i, len(retained[i]))
		}
	}
}

func TestListenPooled_ReleasesRespBuf(t *testing.T) {
	var (
		releases atomic.Int64
		mu       sync.Mutex
		pool     = sync.Pool{New: func() any { b := make([]byte, 0, 1024); return &b }}
	)
	releaseFn := func(bp *[]byte) {
		releases.Add(1)
		*bp = (*bp)[:0]
		pool.Put(bp)
	}

	srv := New(Config{MaxSmallFrameBytes: 4096})
	addr, err := srv.ListenPooled("127.0.0.1:0", func(ctx context.Context, msgID uint8, payload []byte) (uint8, []byte, *[]byte, func(*[]byte), error) {
		if cap(payload) != len(payload) {
			return 0, nil, nil, nil, errors.New("inbound payload slice cap must equal len")
		}
		bp := pool.Get().(*[]byte)
		*bp = append((*bp)[:0], payload...)
		switch msgID {
		case 1:
			return msgID, *bp, bp, releaseFn, nil
		case 2:
			return msgID, nil, bp, releaseFn, errors.New("boom")
		case 3:
			// Oversized response triggers ErrFrameTooLarge; bp must still release.
			big := make([]byte, 8192)
			*bp = big
			return msgID, *bp, bp, releaseFn, nil
		default:
			mu.Lock()
			mu.Unlock()
			return msgID, *bp, bp, releaseFn, nil
		}
	})
	if err != nil {
		t.Fatalf("ListenPooled: %v", err)
	}
	defer func() { _ = srv.Close() }()

	cli := New(Config{MaxSmallFrameBytes: 4096})
	defer func() { _ = cli.Close() }()

	ctx := context.Background()
	want := []byte("hello-pooled-response")
	_, got, err := cli.Call(ctx, addr, 1, want)
	if err != nil {
		t.Fatalf("Call(1): %v", err)
	}
	if !bytes.Equal(got, want) {
		t.Fatalf("Call(1) got %q want %q", got, want)
	}

	if _, _, err := cli.Call(ctx, addr, 2, want); err == nil {
		t.Fatalf("Call(2) expected error")
	}
	if _, _, err := cli.Call(ctx, addr, 3, want); !errors.Is(err, ErrFrameTooLarge) {
		t.Fatalf("Call(3) expected ErrFrameTooLarge, got %v", err)
	}

	// Close server so all handleRequest defers are guaranteed to have finished.
	_ = srv.Close()
	if gotRel := releases.Load(); gotRel != 3 {
		t.Fatalf("expected 3 pooled response releases, got %d", gotRel)
	}
}

func TestListenPooled_ConcurrentAndCancellationReleasesRespBuf(t *testing.T) {
	var (
		acquired atomic.Int64
		released atomic.Int64
		pool     = sync.Pool{New: func() any { b := make([]byte, 0, 1024); return &b }}
	)
	releaseFn := func(bp *[]byte) {
		released.Add(1)
		*bp = (*bp)[:0]
		pool.Put(bp)
	}

	srv := New(Config{})
	addr, err := srv.ListenPooled("127.0.0.1:0", func(ctx context.Context, msgID uint8, payload []byte) (uint8, []byte, *[]byte, func(*[]byte), error) {
		if cap(payload) != len(payload) {
			return 0, nil, nil, nil, errors.New("inbound payload cap != len")
		}
		bp := pool.Get().(*[]byte)
		acquired.Add(1)
		*bp = append((*bp)[:0], payload...)
		if msgID == 99 {
			// Hold briefly until caller cancels context; respBuf must still release.
			<-ctx.Done()
			return msgID, *bp, bp, releaseFn, nil
		}
		return msgID, *bp, bp, releaseFn, nil
	})
	if err != nil {
		t.Fatalf("ListenPooled: %v", err)
	}

	cli := New(Config{ControlStreamsPerNode: 4, BulkStreamsPerNode: 2})
	defer func() { _ = cli.Close() }()

	var wg sync.WaitGroup
	for g := 0; g < 8; g++ {
		wg.Add(1)
		go func(id int) {
			defer wg.Done()
			for i := 0; i < 40; i++ {
				req := make([]byte, 64+(i%8)*128)
				for k := range req {
					req[k] = byte((id*31 + i + k) & 0xff)
				}
				if i%10 == 0 {
					cctx, cancel := context.WithCancel(context.Background())
					cancel()
					_, _, _ = cli.Call(cctx, addr, 99, req)
					continue
				}
				_, got, callErr := cli.Call(context.Background(), addr, 1, req)
				if callErr != nil {
					t.Errorf("g=%d i=%d Call: %v", id, i, callErr)
					return
				}
				if !bytes.Equal(got, req) {
					t.Errorf("g=%d i=%d response mismatch", id, i)
					return
				}
			}
		}(g)
	}
	wg.Wait()

	// Closing server waits for all in-flight handlers and their defers.
	_ = srv.Close()
	if acq, rel := acquired.Load(), released.Load(); acq != rel || acq == 0 {
		t.Fatalf("pooled respBuf mismatch: acquired=%d released=%d", acq, rel)
	}
}

func BenchmarkReadNextMessageSmallFrame(b *testing.B) {
	for _, tc := range []struct {
		name string
		size int
	}{
		{"256B", 256},
		{"4KiB", 4 << 10},
		{"32KiB", 32 << 10},
	} {
		frame := make([]byte, frameHeaderSize+tc.size)
		encodeFrameHeader(frame, tc.size, 32, 1, 0)
		respFrame := make([]byte, frameHeaderSize+tc.size)
		encodeFrameHeader(respFrame, tc.size, 32, 1, flagResponse)

		b.Run("ServerPooled_"+tc.name, func(b *testing.B) {
			var r bytes.Reader
			br := bufio.NewReaderSize(&r, frameHeaderSize+tc.size)
			stats := &transportStats{}
			sb := streamBase{
				br:         br,
				lane:       laneControl,
				maxPayload: MaxSmallFrameBytes,
				stats:      stats,
				counter:    stats.counter(),
				closed:     make(chan struct{}),
			}
			reassembly := map[uint64]*reassemblyEntry{}
			rejected := map[uint64]rejectedChunk{}
			reassemblyBytes := 0
			b.ReportAllocs()
			b.SetBytes(int64(tc.size))
			b.ResetTimer()
			for i := 0; i < b.N; i++ {
				r.Reset(frame)
				br.Reset(&r)
				_, _, _, _, bp, cls, _, err := sb.readNextMessage(reassembly, &reassemblyBytes, rejected, false, nil, nil)
				if err != nil {
					b.Fatalf("readNextMessage: %v", err)
				}
				putBulkRecvBuf(bp, cls)
			}
		})

		b.Run("ClientOwned_"+tc.name, func(b *testing.B) {
			var r bytes.Reader
			br := bufio.NewReaderSize(&r, frameHeaderSize+tc.size)
			stats := &transportStats{}
			sb := streamBase{
				br:         br,
				lane:       laneControl,
				maxPayload: MaxSmallFrameBytes,
				stats:      stats,
				counter:    stats.counter(),
				closed:     make(chan struct{}),
			}
			reassembly := map[uint64]*reassemblyEntry{}
			rejected := map[uint64]rejectedChunk{}
			reassemblyBytes := 0
			b.ReportAllocs()
			b.SetBytes(int64(tc.size))
			b.ResetTimer()
			for i := 0; i < b.N; i++ {
				r.Reset(respFrame)
				br.Reset(&r)
				_, _, _, _, bp, cls, _, err := sb.readNextMessage(reassembly, &reassemblyBytes, rejected, true, nil, nil)
				if err != nil {
					b.Fatalf("readNextMessage: %v", err)
				}
				putBulkRecvBuf(bp, cls)
			}
		})
	}
}
