package tcp

import (
	"bytes"
	"context"
	"errors"
	"io"
	"net"
	"sync"
	"sync/atomic"
	"testing"
	"time"
)

func TestKeyedStreamAffinity(t *testing.T) {
	_, addr := startEchoServer(t, Config{}, func(ctx context.Context, msgID uint8, payload []byte) (uint8, []byte, error) {
		return msgID, payload, nil
	})

	cli := New(Config{
		ControlStreamsPerNode: 4,
		BulkStreamsPerNode:    DefaultBulkStreamsPerNode,
	})
	defer func() { _ = cli.Close() }()

	if DefaultBulkStreamsPerNode != 8 {
		t.Fatalf("DefaultBulkStreamsPerNode = %d, want 8", DefaultBulkStreamsPerNode)
	}

	ctx := context.Background()
	// Key 2 on control lane must dial only control slot 2%4 = 2.
	for i := 0; i < 8; i++ {
		respID, resp, err := cli.CallKeyed(ctx, addr, 2, 1, []byte("ctrl-key-2"))
		if err != nil || respID != 1 || string(resp) != "ctrl-key-2" {
			t.Fatalf("CallKeyed iter %d failed: id=%d resp=%q err=%v", i, respID, resp, err)
		}
	}

	cli.peersMu.RLock()
	pool := cli.peers[addr]
	cli.peersMu.RUnlock()
	if pool == nil {
		t.Fatal("expected peer pool")
	}
	for i := range pool.control {
		got := pool.control[i].stream.Load()
		if i == 2 && got == nil {
			t.Fatalf("expected control slot 2 to be dialed")
		}
		if i != 2 && got != nil {
			t.Fatalf("expected control slot %d to remain undialed, got %p", i, got)
		}
	}

	// Key 5 on bulk lane must dial only bulk slot 5%8 = 5.
	for i := 0; i < 4; i++ {
		respID, resp, err := cli.CallBulkKeyed(ctx, addr, 5, 1, []byte("bulk-key-5"))
		if err != nil || respID != 1 || string(resp) != "bulk-key-5" {
			t.Fatalf("CallBulkKeyed iter %d failed: id=%d resp=%q err=%v", i, respID, resp, err)
		}
	}
	for i := range pool.bulk {
		got := pool.bulk[i].stream.Load()
		if i == 5 && got == nil {
			t.Fatalf("expected bulk slot 5 to be dialed")
		}
		if i != 5 && got != nil {
			t.Fatalf("expected bulk slot %d to remain undialed, got %p", i, got)
		}
	}

	// Keys 0..7 distribute across all 8 bulk streams.
	for key := uint64(0); key < uint64(DefaultBulkStreamsPerNode); key++ {
		if _, _, err := cli.CallBulkKeyed(ctx, addr, key, 1, []byte("spread")); err != nil {
			t.Fatalf("CallBulkKeyed(key=%d) failed: %v", key, err)
		}
	}
	for i := range pool.bulk {
		if pool.bulk[i].stream.Load() == nil {
			t.Fatalf("expected bulk slot %d to be dialed", i)
		}
	}
}

func TestClientWriteQueueCancelOrderingInvariants(t *testing.T) {
	t.Run("cancel before first chunk popped drops all chunks and sends zero cancels", func(t *testing.T) {
		q := newClientWriteQueue(32, maxCancelQueueCap)
		defer q.close()

		closed := make(chan struct{})
		for chunk := 0; chunk < 4; chunk++ {
			bp, cls := getFrameBuf(frameHeaderSize + 16)
			encodeFrameHeader((*bp)[:frameHeaderSize+16], 16, 1, 42, flagChunk)
			ok, err := q.enqueue(context.Background(), closed, writeItem{
				bp:        bp,
				n:         frameHeaderSize + 16,
				poolClass: cls,
				reqID:     42,
				isChunk:   true,
				isFinal:   chunk == 3,
			}, func() error { return ErrStreamBroken })
			if !ok || err != nil {
				t.Fatalf("enqueue chunk %d: ok=%v err=%v", chunk, ok, err)
			}
		}

		// Queue another request behind reqID=42 to verify its FIFO order is preserved.
		bpOther, clsOther := getFrameBuf(frameHeaderSize + 8)
		encodeFrameHeader((*bpOther)[:frameHeaderSize+8], 8, 1, 99, 0)
		if ok, err := q.enqueue(context.Background(), closed, writeItem{
			bp:        bpOther,
			n:         frameHeaderSize + 8,
			poolClass: clsOther,
			reqID:     99,
			isFinal:   true,
		}, func() error { return ErrStreamBroken }); !ok || err != nil {
			t.Fatalf("enqueue other: ok=%v err=%v", ok, err)
		}

		sentCancel := q.cancelRequest(42, 1, 0, true, nil)
		if sentCancel {
			t.Fatal("expected zero cancel frames when canceled before first chunk hit the wire")
		}

		// Racing chunk enqueue for canceled reqID=42 must be rejected.
		bpLate, clsLate := getFrameBuf(frameHeaderSize + 16)
		if ok, err := q.enqueue(context.Background(), closed, writeItem{
			bp:        bpLate,
			n:         frameHeaderSize + 16,
			poolClass: clsLate,
			reqID:     42,
			isChunk:   true,
			isFinal:   true,
		}, func() error { return ErrStreamBroken }); ok || !errors.Is(err, context.Canceled) {
			t.Fatalf("expected late chunk enqueue for canceled req to fail with Canceled, got ok=%v err=%v", ok, err)
		}

		// Only reqID=99 should remain.
		items := q.popBatch(nil, 4, MaxSmallFrameBytes)
		if len(items) != 1 || items[0].reqID != 99 || items[0].isCancel {
			t.Fatalf("expected only reqID=99 data frame, got %+v", items)
		}
		putFrameBuf(items[0].bp, items[0].poolClass)

		if more := q.popBatch(nil, 4, MaxSmallFrameBytes); len(more) != 0 {
			t.Fatal("expected queue to be empty after popping reqID=99")
		}
	})

	t.Run("cancel midway through chunked request drops unsent chunks and prioritizes chunk-cancel", func(t *testing.T) {
		q := newClientWriteQueue(32, maxCancelQueueCap)
		defer q.close()

		closed := make(chan struct{})
		for chunk := 0; chunk < 4; chunk++ {
			bp, cls := getFrameBuf(frameHeaderSize + 16)
			encodeFrameHeader((*bp)[:frameHeaderSize+16], 16, 1, 77, flagChunk)
			if _, err := q.enqueue(context.Background(), closed, writeItem{
				bp:        bp,
				n:         frameHeaderSize + 16,
				poolClass: cls,
				reqID:     77,
				isChunk:   true,
				isFinal:   chunk == 3,
			}, func() error { return ErrStreamBroken }); err != nil {
				t.Fatalf("enqueue chunk %d: %v", chunk, err)
			}
		}

		// Enqueue another shard's data frame behind reqID=77.
		bpOther, clsOther := getFrameBuf(frameHeaderSize + 16)
		encodeFrameHeader((*bpOther)[:frameHeaderSize+16], 16, 1, 88, 0)
		if _, err := q.enqueue(context.Background(), closed, writeItem{
			bp:        bpOther,
			n:         frameHeaderSize + 16,
			poolClass: clsOther,
			reqID:     88,
			isFinal:   true,
		}, func() error { return ErrStreamBroken }); err != nil {
			t.Fatalf("enqueue other: %v", err)
		}

		// Simulate writeLoop popping Chunk 1 of reqID=77 (chunked pop stops at 1).
		firstBatch := q.popBatch(nil, 8, MaxSmallFrameBytes)
		if len(firstBatch) != 1 || firstBatch[0].reqID != 77 || firstBatch[0].isFinal {
			t.Fatalf("expected single non-final Chunk 1 of reqID=77, got %+v", firstBatch)
		}
		putFrameBuf(firstBatch[0].bp, firstBatch[0].poolClass)

		// Cancel reqID=77 midway: chunks 2..4 must be dropped atomically and
		// flagChunk|flagFinalChunk|flagCancel must jump ahead of reqID=88.
		if !q.cancelRequest(77, 1, 0, true, nil) {
			t.Fatal("expected chunk-cancel frame to be queued")
		}

		cancelBatch := q.popBatch(nil, 8, MaxSmallFrameBytes)
		if len(cancelBatch) != 1 || !cancelBatch[0].isCancel || cancelBatch[0].reqID != 77 {
			t.Fatalf("expected priority chunk-cancel for reqID=77 next, got %+v", cancelBatch)
		}
		flags := (*cancelBatch[0].bp)[13]
		wantFlags := flagChunk | flagFinalChunk | flagCancel
		if flags != wantFlags {
			t.Fatalf("cancel flags = 0x%x, want 0x%x", flags, wantFlags)
		}
		putFrameBuf(cancelBatch[0].bp, cancelBatch[0].poolClass)

		// Next item must be reqID=88 (no continuation chunks of reqID=77!).
		nextBatch := q.popBatch(nil, 8, MaxSmallFrameBytes)
		if len(nextBatch) != 1 || nextBatch[0].reqID != 88 || nextBatch[0].isCancel {
			t.Fatalf("expected reqID=88 after cancel, got %+v", nextBatch)
		}
		putFrameBuf(nextBatch[0].bp, nextBatch[0].poolClass)

		if more := q.popBatch(nil, 8, MaxSmallFrameBytes); len(more) != 0 {
			t.Fatal("expected no remaining items after reqID=88")
		}
	})

	t.Run("cancel after all frames popped queues flagCancel ahead of other queued data", func(t *testing.T) {
		q := newClientWriteQueue(32, maxCancelQueueCap)
		defer q.close()

		closed := make(chan struct{})
		for _, id := range []uint64{10, 20} {
			bp, cls := getFrameBuf(frameHeaderSize + 8)
			encodeFrameHeader((*bp)[:frameHeaderSize+8], 8, 1, id, 0)
			if _, err := q.enqueue(context.Background(), closed, writeItem{
				bp:        bp,
				n:         frameHeaderSize + 8,
				poolClass: cls,
				reqID:     id,
				isFinal:   true,
			}, func() error { return ErrStreamBroken }); err != nil {
				t.Fatalf("enqueue %d: %v", id, err)
			}
		}

		// Pop reqID=10 (unchunked final frame), leaving reqID=20 queued.
		b10 := q.popBatch(nil, 1, MaxSmallFrameBytes)
		if len(b10) != 1 || b10[0].reqID != 10 {
			t.Fatalf("expected reqID=10, got %+v", b10)
		}
		putFrameBuf(b10[0].bp, b10[0].poolClass)

		// Non-chunked pop must not populate per-request state maps.
		q.mu.Lock()
		if len(q.reqState) != 0 || len(q.canceled) != 0 {
			q.mu.Unlock()
			t.Fatalf("expected zero map entries for non-chunked frames, got reqState=%d canceled=%d", len(q.reqState), len(q.canceled))
		}
		q.mu.Unlock()

		// Cancel reqID=10 (already popped): must queue non-chunk flagCancel ahead of reqID=20.
		if !q.cancelRequest(10, 1, 0, false, nil) {
			t.Fatal("expected flagCancel to be queued")
		}
		// Cancel reqID=20 (still queued): must drop silently with zero cancel frames.
		if q.cancelRequest(20, 1, 0, false, nil) {
			t.Fatal("expected queued non-chunked reqID=20 to drop silently without cancel frame")
		}
		cancelBatch := q.popBatch(nil, 4, MaxSmallFrameBytes)
		if len(cancelBatch) != 1 || !cancelBatch[0].isCancel || cancelBatch[0].reqID != 10 {
			t.Fatalf("expected flagCancel for reqID=10, got %+v", cancelBatch)
		}
		if flags := (*cancelBatch[0].bp)[13]; flags != flagCancel {
			t.Fatalf("cancel flags = 0x%x, want 0x%x", flags, flagCancel)
		}
		putFrameBuf(cancelBatch[0].bp, cancelBatch[0].poolClass)

		if rest := q.popBatch(nil, 4, MaxSmallFrameBytes); len(rest) != 0 {
			t.Fatalf("expected empty queue after dropping reqID=20, got %+v", rest)
		}
	})

	t.Run("popBatch drains small frames under one lock and caps large unchunked frames to preserve cancel drop", func(t *testing.T) {
		q := newClientWriteQueue(32, maxCancelQueueCap)
		defer q.close()
		closed := make(chan struct{})
		for id := uint64(1); id <= 8; id++ {
			bp, cls := getFrameBuf(frameHeaderSize + 8)
			encodeFrameHeader((*bp)[:frameHeaderSize+8], 8, 1, id, 0)
			if _, err := q.enqueue(context.Background(), closed, writeItem{
				bp:        bp,
				n:         frameHeaderSize + 8,
				poolClass: cls,
				reqID:     id,
				isFinal:   true,
			}, func() error { return ErrStreamBroken }); err != nil {
				t.Fatalf("enqueue %d: %v", id, err)
			}
		}
		batch := q.popBatch(nil, 64, MaxSmallFrameBytes)
		if len(batch) != 8 {
			t.Fatalf("popBatch small len = %d, want 8", len(batch))
		}
		for i, it := range batch {
			if it.reqID != uint64(i+1) {
				t.Fatalf("batch[%d].reqID = %d, want %d", i, it.reqID, i+1)
			}
			putFrameBuf(it.bp, it.poolClass)
		}

		// Large unchunked frames (512 KiB > 256 KiB cap) must pop one at a time
		// so subsequent queued frames remain eligible for Case 1 silent drop.
		for _, id := range []uint64{101, 102} {
			sz := frameHeaderSize + (512 << 10)
			bp, cls := getFrameBuf(sz)
			encodeFrameHeader((*bp)[:sz], 512<<10, 1, id, 0)
			if _, err := q.enqueue(context.Background(), closed, writeItem{
				bp:        bp,
				n:         sz,
				poolClass: cls,
				reqID:     id,
				isFinal:   true,
			}, func() error { return ErrStreamBroken }); err != nil {
				t.Fatalf("enqueue large %d: %v", id, err)
			}
		}
		firstLarge := q.popBatch(nil, 64, MaxSmallFrameBytes)
		if len(firstLarge) != 1 || firstLarge[0].reqID != 101 {
			t.Fatalf("expected 1 large frame (reqID=101), got len=%d", len(firstLarge))
		}
		putFrameBuf(firstLarge[0].bp, firstLarge[0].poolClass)

		// reqID=102 is still queued and must drop silently on cancel!
		if q.cancelRequest(102, 1, 0, false, nil) {
			t.Fatal("expected queued large unchunked reqID=102 to drop silently without cancel frame")
		}
		if rest := q.popBatch(nil, 64, MaxSmallFrameBytes); len(rest) != 0 {
			t.Fatalf("expected empty queue after dropping reqID=102, got len=%d", len(rest))
		}
	})
}

func TestMidChunkCancelOverRealTCPPreservesSharedStream(t *testing.T) {
	bulkBlocked := make(chan struct{})
	releaseBulk := make(chan struct{})

	srv, addr := startEchoServer(t, Config{
		BulkChunkThreshold: 1 << 20,
		BulkChunkSize:      1 << 20,
	}, func(ctx context.Context, msgID uint8, payload []byte) (uint8, []byte, error) {
		if msgID == 1 && string(payload) == "paused" {
			select {
			case <-bulkBlocked:
			default:
				close(bulkBlocked)
			}
			select {
			case <-releaseBulk:
				return 1, []byte("held-ok"), nil
			case <-ctx.Done():
				return 0, nil, ctx.Err()
			}
		}
		return msgID, payload, nil
	})

	// Proxy that can briefly pause forwarding from client->server so a chunked
	// request cancels midway with remaining chunks in flight, then unpauses
	// cleanly to verify the shared stream survives with zero ErrStreamBroken.
	proxyLn, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatalf("proxy listen: %v", err)
	}
	var (
		proxyWG   sync.WaitGroup
		pause     atomic.Bool
		unpauseCh = make(chan struct{})
		unpOnce   sync.Once
	)
	unpause := func() { unpOnce.Do(func() { close(unpauseCh) }) }
	defer func() {
		unpause()
		_ = proxyLn.Close()
		proxyWG.Wait()
	}()

	proxyWG.Add(1)
	go func() {
		defer proxyWG.Done()
		for {
			cliConn, err := proxyLn.Accept()
			if err != nil {
				return
			}
			srvConn, err := net.Dial("tcp", addr)
			if err != nil {
				_ = cliConn.Close()
				return
			}
			proxyWG.Add(2)
			go func() {
				defer proxyWG.Done()
				defer func() { _ = srvConn.Close() }()
				buf := make([]byte, 32<<10)
				for {
					if pause.Load() {
						<-unpauseCh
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
	})
	defer func() { _ = cli.Close() }()

	if _, resp, err := cli.CallBulkKeyed(context.Background(), proxyAddr, 1, 1, []byte("warm")); err != nil || string(resp) != "warm" {
		t.Fatalf("warmup failed: resp=%q err=%v", resp, err)
	}
	cli.peersMu.RLock()
	cs1 := cli.peers[proxyAddr].bulk[0].stream.Load()
	cli.peersMu.RUnlock()

	pausedDone := make(chan error, 1)
	go func() {
		_, resp, err := cli.CallBulkKeyed(context.Background(), proxyAddr, 1, 1, []byte("paused"))
		if err == nil && string(resp) != "held-ok" {
			err = errors.New("unexpected paused response")
		}
		pausedDone <- err
	}()
	<-bulkBlocked

	// Pause client->server forwarding and launch a 16 MiB chunked transfer that
	// cancels after 50ms. Because writeQ has a dedicated cancelQueue, canceling
	// drops unsent chunks and sends a clean chunk-cancel without killing cs1.
	pause.Store(true)
	cancelCtx, cancel := context.WithTimeout(context.Background(), 50*time.Millisecond)
	defer cancel()
	_, _, err = cli.CallBulkKeyed(cancelCtx, proxyAddr, 1, 2, makePattern(16<<20, 9))
	if !errors.Is(err, context.DeadlineExceeded) {
		t.Fatalf("expected DeadlineExceeded, got %v", err)
	}

	unpause()
	close(releaseBulk)

	// shared stream must stay healthy and paused request must complete without ErrStreamBroken!
	if pausedErr := <-pausedDone; pausedErr != nil {
		t.Fatalf("concurrent request on shared stream failed after mid-chunk cancel: %v", pausedErr)
	}
	if cs1.isFailed() {
		t.Fatal("shared bulk clientStream was unexpectedly failed on healthy mid-chunk cancel")
	}

	// Next large chunked request on the exact same stream must succeed cleanly.
	verifyPayload := makePattern(5<<20, 31)
	respID, resp, err := cli.CallBulkKeyed(context.Background(), proxyAddr, 1, 2, verifyPayload)
	if err != nil {
		t.Fatalf("post-cancel CallBulkKeyed failed: %v", err)
	}
	if respID != 2 || !bytes.Equal(resp, verifyPayload) {
		t.Fatalf("post-cancel mismatch: id=%d len=%d", respID, len(resp))
	}

	cli.peersMu.RLock()
	csAfter := cli.peers[proxyAddr].bulk[0].stream.Load()
	cli.peersMu.RUnlock()
	if csAfter != cs1 {
		t.Fatalf("expected same healthy clientStream to be reused (before=%p after=%p)", cs1, csAfter)
	}

	// Verify server bulk receive budget returned to 0 after cancel + completion.
	deadline := time.Now().Add(2 * time.Second)
	for srv.MetricsSnapshot().BulkRecvBytesUsed != 0 && time.Now().Before(deadline) {
		time.Sleep(5 * time.Millisecond)
	}
	if got := srv.MetricsSnapshot().BulkRecvBytesUsed; got != 0 {
		t.Fatalf("server BulkRecvBytesUsed = %d, want 0", got)
	}
}

func TestSplitReplAndNormalBulkPendingBudgets(t *testing.T) {
	clientConn, serverConn := net.Pipe()
	defer func() { _ = clientConn.Close() }()
	defer func() { _ = serverConn.Close() }()

	cfg := (Config{}).withDefaults()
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
			return msgID, payload, nil
		},
		make(chan struct{}, 4),
		make(chan struct{}, 4),
		make(chan struct{}, 4),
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

	if want := max(8<<20, cfg.MaxBulkFrameBytes/4); ss.normalPending.maxBytes != want {
		t.Fatalf("normalPending.maxBytes = %d, want %d", ss.normalPending.maxBytes, want)
	}
	if want := max(32<<20, cfg.MaxBulkFrameBytes); ss.replPending.maxBytes != want {
		t.Fatalf("replPending.maxBytes = %d, want %d", ss.replPending.maxBytes, want)
	}
}

func TestNodeWideBulkRecvBudgetAcrossStreamsAndPeers(t *testing.T) {
	entered := make(chan struct{}, 4)
	release := make(chan struct{})

	// 8 MiB node-wide bulk recv budget shared across all streams and peers.
	srv, addr := startEchoServer(t, Config{
		MaxNodeBulkRecvBytes:      8 << 20,
		BulkChunkThreshold:        1 << 20,
		BulkChunkSize:             1 << 20,
		MaxConcurrentBulkHandlers: 8,
		MaxConcurrentReplHandlers: 8,
	}, func(ctx context.Context, msgID uint8, payload []byte) (uint8, []byte, error) {
		if msgID == 1 {
			entered <- struct{}{}
			select {
			case <-release:
				return 1, []byte("ok"), nil
			case <-ctx.Done():
				return 0, nil, ctx.Err()
			}
		}
		return msgID, []byte("ok"), nil
	})

	cli1 := New(Config{BulkStreamsPerNode: 2, BulkChunkThreshold: 1 << 20, BulkChunkSize: 1 << 20})
	cli2 := New(Config{BulkStreamsPerNode: 2, BulkChunkThreshold: 1 << 20, BulkChunkSize: 1 << 20})
	defer func() { _ = cli1.Close() }()
	defer func() { _ = cli2.Close() }()

	// peer 1 reserves 4 MiB, Peer 2 reserves 4 MiB -> 8 MiB total (fills node budget).
	p4 := makePattern(4<<20, 5)
	done1 := make(chan error, 1)
	done2 := make(chan error, 1)
	go func() {
		_, _, err := cli1.CallBulkKeyed(context.Background(), addr, 0, 1, p4)
		done1 <- err
	}()
	go func() {
		_, _, err := cli2.CallBulkKeyed(context.Background(), addr, 1, 1, p4)
		done2 <- err
	}()

	for i := 0; i < 2; i++ {
		select {
		case <-entered:
		case <-time.After(3 * time.Second):
			t.Fatalf("holder %d did not enter handler", i)
		}
	}

	if got := srv.MetricsSnapshot().BulkRecvBytesUsed; got != 8<<20 {
		t.Fatalf("BulkRecvBytesUsed = %d, want %d", got, 8<<20)
	}

	// A 3rd bulk request (2 MiB, chunked) on another stream must be rejected
	// with ErrOverloaded because the node-wide budget is exhausted.
	_, _, err := cli1.CallBulkKeyed(context.Background(), addr, 1, 2, makePattern(2<<20, 7))
	if !errors.Is(err, ErrOverloaded) {
		t.Fatalf("expected ErrOverloaded when node bulk recv budget exhausted, got %v", err)
	}

	// An unchunked bulk request (512 KiB) must also be rejected with ErrOverloaded.
	_, _, err = cli2.CallBulkKeyed(context.Background(), addr, 0, 2, makePattern(512<<10, 9))
	if !errors.Is(err, ErrOverloaded) {
		t.Fatalf("expected ErrOverloaded for unchunked bulk when budget exhausted, got %v", err)
	}

	close(release)
	if err := <-done1; err != nil {
		t.Fatalf("holder 1 failed: %v", err)
	}
	if err := <-done2; err != nil {
		t.Fatalf("holder 2 failed: %v", err)
	}

	deadline := time.Now().Add(2 * time.Second)
	for srv.MetricsSnapshot().BulkRecvBytesUsed != 0 && time.Now().Before(deadline) {
		time.Sleep(5 * time.Millisecond)
	}
	if got := srv.MetricsSnapshot().BulkRecvBytesUsed; got != 0 {
		t.Fatalf("BulkRecvBytesUsed after completion = %d, want 0", got)
	}

	// Subsequent bulk request succeeds once budget is released.
	if _, resp, err := cli1.CallBulkKeyed(context.Background(), addr, 1, 2, makePattern(2<<20, 11)); err != nil || string(resp) != "ok" {
		t.Fatalf("post-release CallBulkKeyed failed: resp=%q err=%v", resp, err)
	}
}

func TestCoordinatorIsolationWhenReplHandlersSaturated(t *testing.T) {
	const replSlots = 2
	replEntered := make(chan struct{}, replSlots)
	releaseRepl := make(chan struct{})

	srv, addr := startEchoServer(t, Config{
		MaxConcurrentReplHandlers:  replSlots,
		MaxConcurrentCoordHandlers: 4,
	}, func(ctx context.Context, msgID uint8, payload []byte) (uint8, []byte, error) {
		if msgID >= 1 && msgID <= 31 {
			replEntered <- struct{}{}
			select {
			case <-releaseRepl:
				return msgID, []byte("repl-ok"), nil
			case <-ctx.Done():
				return 0, nil, ctx.Err()
			}
		}
		if msgID >= 64 && msgID <= 95 {
			return msgID, []byte("coord-ok"), nil
		}
		return msgID, payload, nil
	})

	cli := New(Config{ControlStreamsPerNode: 1})
	defer func() { _ = cli.Close() }()

	// Saturate 100% of replHandlerSem with blocked replication RPCs.
	var replWG sync.WaitGroup
	for i := 0; i < replSlots; i++ {
		replWG.Add(1)
		go func() {
			defer replWG.Done()
			_, _, _ = cli.CallKeyed(context.Background(), addr, 0, 1, []byte("repl-block"))
		}()
	}
	for i := 0; i < replSlots; i++ {
		select {
		case <-replEntered:
		case <-time.After(3 * time.Second):
			t.Fatalf("repl holder %d never entered", i)
		}
	}

	if snap := srv.MetricsSnapshot(); snap.ReplSlotsInUse != replSlots {
		t.Fatalf("ReplSlotsInUse = %d, want %d", snap.ReplSlotsInUse, replSlots)
	}

	// Coordinator RPCs (msgID 64..95) on the EXACT SAME control stream must
	// execute immediately on coordHandlerSem while replHandlerSem is 100% full.
	for _, coordID := range []uint8{64, 72, 95} {
		ctx, cancel := context.WithTimeout(context.Background(), time.Second)
		respID, resp, err := cli.CallKeyed(ctx, addr, 0, coordID, []byte("coord-ping"))
		cancel()
		if err != nil {
			t.Fatalf("coordinator RPC msgID=%d failed while replHandlerSem saturated: %v", coordID, err)
		}
		if respID != coordID || string(resp) != "coord-ok" {
			t.Fatalf("coordinator RPC msgID=%d mismatch: id=%d resp=%q", coordID, respID, resp)
		}
	}

	close(releaseRepl)
	replWG.Wait()
}

func TestBulkChunkThreshold1MiBAndUnchunkedRecvPool(t *testing.T) {
	if BulkChunkThreshold != 1<<20 {
		t.Fatalf("BulkChunkThreshold = %d, want %d", BulkChunkThreshold, 1<<20)
	}

	srv, addr := startEchoServer(t, Config{}, func(ctx context.Context, msgID uint8, payload []byte) (uint8, []byte, error) {
		return msgID, payload, nil
	})
	cli := New(Config{})
	defer func() { _ = cli.Close() }()

	// Unchunked bulk frame (512 KiB: > MaxSmallFrameBytes, <= BulkChunkThreshold)
	// uses bulkRecvPools without chunking.
	p512 := makePattern(512<<10, 3)
	respID, resp, release, err := cli.CallBulkPooled(context.Background(), addr, 1, p512)
	if err != nil {
		t.Fatalf("CallBulkPooled 512K: %v", err)
	}
	if respID != 1 || !bytes.Equal(resp, p512) {
		release()
		t.Fatalf("512K mismatch: id=%d len=%d", respID, len(resp))
	}
	release()
	if got := cli.Stats().ChunksSent; got != 0 {
		t.Fatalf("expected 0 chunks sent for 512 KiB payload, got %d", got)
	}

	// 1.5 MiB payload (> 1 MiB BulkChunkThreshold) chunks into 2 chunks.
	p1536 := makePattern(1536<<10, 9)
	respID, resp, release, err = cli.CallBulkPooled(context.Background(), addr, 1, p1536)
	if err != nil {
		t.Fatalf("CallBulkPooled 1.5M: %v", err)
	}
	if respID != 1 || !bytes.Equal(resp, p1536) {
		release()
		t.Fatalf("1.5M mismatch: id=%d len=%d", respID, len(resp))
	}
	release()
	if got := cli.Stats().ChunksSent; got != 2 {
		t.Fatalf("expected 2 chunks sent for 1.5 MiB payload, got %d", got)
	}

	deadline := time.Now().Add(2 * time.Second)
	for srv.MetricsSnapshot().BulkRecvBytesUsed != 0 && time.Now().Before(deadline) {
		time.Sleep(5 * time.Millisecond)
	}
	if got := srv.MetricsSnapshot().BulkRecvBytesUsed; got != 0 {
		t.Fatalf("server BulkRecvBytesUsed = %d, want 0", got)
	}
}

func TestNodeWideBulkRecvBudgetPartitionProtectsReplication(t *testing.T) {
	clientEntered := make(chan struct{}, 4)
	releaseClient := make(chan struct{})
	replEntered := make(chan struct{}, 4)
	releaseRepl := make(chan struct{})

	// 8 MiB node-wide bulk recv budget: non-priority client bulk writes (msgID 48)
	// are capped at 50% (4 MiB), reserving the other 50% strictly for priority
	// bulk replication/catchup (msgID 1..31).
	srv, addr := startEchoServer(t, Config{
		MaxNodeBulkRecvBytes:      8 << 20,
		BulkChunkThreshold:        1 << 20,
		BulkChunkSize:             1 << 20,
		MaxConcurrentBulkHandlers: 8,
		MaxConcurrentReplHandlers: 8,
	}, func(ctx context.Context, msgID uint8, payload []byte) (uint8, []byte, error) {
		switch msgID {
		case 48:
			clientEntered <- struct{}{}
			select {
			case <-releaseClient:
				return msgID, []byte("client-ok"), nil
			case <-ctx.Done():
				return 0, nil, ctx.Err()
			}
		case 1:
			replEntered <- struct{}{}
			select {
			case <-releaseRepl:
				return msgID, []byte("repl-ok"), nil
			case <-ctx.Done():
				return 0, nil, ctx.Err()
			}
		default:
			return msgID, []byte("ok"), nil
		}
	})

	cli := New(Config{BulkStreamsPerNode: 4, BulkChunkThreshold: 1 << 20, BulkChunkSize: 1 << 20})
	defer func() { _ = cli.Close() }()

	// First client bulk write (4 MiB) fills 100% of the 50% non-priority partition.
	clientDone := make(chan error, 1)
	go func() {
		_, resp, err := cli.CallBulkKeyed(context.Background(), addr, 0, 48, makePattern(4<<20, 1))
		if err == nil && string(resp) != "client-ok" {
			err = errors.New("unexpected client response")
		}
		clientDone <- err
	}()
	select {
	case <-clientEntered:
	case <-time.After(3 * time.Second):
		t.Fatal("client bulk holder did not enter handler")
	}

	// Second client bulk write (1 MiB) must be rejected with ErrOverloaded even
	// though 4 MiB of total budget remains, because non-priority is capped at 50%.
	_, _, err := cli.CallBulkKeyed(context.Background(), addr, 1, 48, makePattern(1<<20, 2))
	if !errors.Is(err, ErrOverloaded) {
		t.Fatalf("expected ErrOverloaded for client bulk exceeding 50%% partition, got %v", err)
	}

	// Priority bulk replication (4 MiB, msgID=1) MUST succeed immediately on the
	// reserved 50% partition without being starved by saturated client writes!
	replDone := make(chan error, 1)
	go func() {
		_, resp, err := cli.CallBulkKeyed(context.Background(), addr, 2, 1, makePattern(4<<20, 3))
		if err == nil && string(resp) != "repl-ok" {
			err = errors.New("unexpected repl response")
		}
		replDone <- err
	}()
	select {
	case <-replEntered:
	case <-time.After(3 * time.Second):
		t.Fatal("priority replication bulk write was starved by client bulk traffic")
	}

	if got := srv.MetricsSnapshot().BulkRecvBytesUsed; got != 8<<20 {
		t.Fatalf("BulkRecvBytesUsed = %d, want %d", got, 8<<20)
	}

	close(releaseRepl)
	close(releaseClient)
	if err := <-replDone; err != nil {
		t.Fatalf("priority replication failed: %v", err)
	}
	if err := <-clientDone; err != nil {
		t.Fatalf("client bulk holder failed: %v", err)
	}

	deadline := time.Now().Add(2 * time.Second)
	for srv.MetricsSnapshot().BulkRecvBytesUsed != 0 && time.Now().Before(deadline) {
		time.Sleep(5 * time.Millisecond)
	}
	if got := srv.MetricsSnapshot().BulkRecvBytesUsed; got != 0 {
		t.Fatalf("BulkRecvBytesUsed after completion = %d, want 0", got)
	}
}

func TestWatchTableLongPollDoesNotStarveCoordinatorRPCs(t *testing.T) {
	const watchCount = 132 // exceeds defaultMaxConcurrentCoordHandlers (128)
	watchEntered := make(chan struct{}, watchCount)
	releaseWatches := make(chan struct{})

	srv, addr := startEchoServer(t, Config{
		MaxConcurrentBulkHandlers:  1,
		MaxConcurrentCoordHandlers: defaultMaxConcurrentCoordHandlers,
	}, func(ctx context.Context, msgID uint8, payload []byte) (uint8, []byte, error) {
		if msgID == msgIDWatchTableReq {
			watchEntered <- struct{}{}
			select {
			case <-releaseWatches:
				return msgID, []byte("watch-ok"), nil
			case <-ctx.Done():
				return 0, nil, ctx.Err()
			}
		}
		if msgID == 64 || msgID == 66 {
			return msgID, []byte("coord-ok"), nil
		}
		return msgID, payload, nil
	})

	cli := New(Config{BulkStreamsPerNode: 2})
	defer func() { _ = cli.Close() }()

	// Park >128 long-polling MsgWatchTableReq (msgID 70) handlers concurrently.
	var watchWG sync.WaitGroup
	watchErrs := make(chan error, watchCount)
	for i := 0; i < watchCount; i++ {
		watchWG.Add(1)
		go func(k uint64) {
			defer watchWG.Done()
			_, resp, err := cli.CallBulkKeyed(context.Background(), addr, k, msgIDWatchTableReq, []byte("watch"))
			if err != nil {
				watchErrs <- err
				return
			}
			if string(resp) != "watch-ok" {
				watchErrs <- errors.New("unexpected watch response")
			}
		}(uint64(i))
	}
	for i := 0; i < watchCount; i++ {
		select {
		case <-watchEntered:
		case <-time.After(5 * time.Second):
			t.Fatalf("watch %d/%d did not enter handler", i, watchCount)
		}
	}

	snap := srv.MetricsSnapshot()
	if snap.CoordSlotsInUse != 0 || snap.BulkSlotsInUse != 0 {
		t.Fatalf("parked watches used %d coordinator slots and %d bulk slots", snap.CoordSlotsInUse, snap.BulkSlotsInUse)
	}
	if snap.WatchSlotsInUse != watchCount || snap.WatchSlotsCap != defaultMaxConcurrentHandlers {
		t.Fatalf("watch slots = %d/%d, want %d/%d", snap.WatchSlotsInUse, snap.WatchSlotsCap, watchCount, defaultMaxConcurrentHandlers)
	}

	// Short-lived coordinator RPCs (MsgReportReq=64, MsgProposeReq=66) must
	// execute immediately without blocking behind long-polling table watches.
	for _, coordID := range []uint8{64, 66} {
		ctx, cancel := context.WithTimeout(context.Background(), time.Second)
		respID, resp, err := cli.CallBulkKeyed(ctx, addr, 0, coordID, []byte("coord-ping"))
		cancel()
		if err != nil {
			t.Fatalf("coordinator RPC msgID=%d blocked by MsgWatchTableReq: %v", coordID, err)
		}
		if respID != coordID || string(resp) != "coord-ok" {
			t.Fatalf("coordinator RPC msgID=%d mismatch: id=%d resp=%q", coordID, respID, resp)
		}
	}

	close(releaseWatches)
	watchWG.Wait()
	close(watchErrs)
	for err := range watchErrs {
		t.Fatalf("watch handler failed: %v", err)
	}
}

func TestWatchTablePendingLimitAndCancellation(t *testing.T) {
	srv, addr := startEchoServer(t, Config{
		MaxConcurrentWatchHandlers: 1,
		MaxConcurrentBulkHandlers:  1,
	}, func(ctx context.Context, id uint8, payload []byte) (uint8, []byte, error) {
		if id == msgIDWatchTableReq {
			<-ctx.Done()
			return 0, nil, ctx.Err()
		}
		return id, payload, nil
	})
	cli := New(Config{BulkStreamsPerNode: 3})
	defer cli.Close()
	ctx, stop := context.WithTimeout(t.Context(), 5*time.Second)
	defer stop()
	watchCtx, cancel := context.WithCancel(ctx)
	defer cancel()
	done := make(chan error, 3)
	// three streams share one handler and one waiting slot.
	for key := range uint64(3) {
		go func() {
			_, _, err := cli.CallBulkKeyed(watchCtx, addr, key, msgIDWatchTableReq, []byte("watch"))
			done <- err
		}()
	}
	if err := <-done; !errors.Is(err, ErrOverloaded) {
		t.Fatalf("expected one excess watch to be rejected, got %v", err)
	}
	snap := srv.MetricsSnapshot()
	if snap.WatchSlotsInUse != 1 || snap.WatchSlotsCap != 1 {
		t.Fatalf("watch slots = %d/%d, want 1/1", snap.WatchSlotsInUse, snap.WatchSlotsCap)
	}
	if got := snap.OverloadedByLaneReason["watch"]["pending_budget"]; got != 1 {
		t.Fatalf("OverloadedByLaneReason[watch][pending_budget] = %d, want 1 (full=%+v)", got, snap.OverloadedByLaneReason)
	}
	if got := snap.OverloadedByLaneReason["bulk"]["pending_budget"]; got != 0 {
		t.Fatalf("watch overload misattributed to bulk lane: %+v", snap.OverloadedByLaneReason)
	}
	deltas := srv.DrainMetricDeltas()
	if got := deltas.OverloadedByLaneReason[OverloadLaneWatch][OverloadReasonPendingBudget]; got != 1 {
		t.Fatalf("DrainMetricDeltas watch/pending_budget = %d, want 1", got)
	}
	for _, id := range []uint8{48, 64} {
		if _, _, err := cli.CallBulkKeyed(ctx, addr, 0, id, nil); err != nil {
			t.Fatalf("watch backlog blocked message %d: %v", id, err)
		}
	}
	cancel()
	for range 2 {
		if err := <-done; !errors.Is(err, context.Canceled) {
			t.Fatalf("watch cancellation returned %v", err)
		}
	}
	for {
		p := &srv.watches.pending
		p.mu.Lock()
		empty := p.count == 0 && p.bytes == 0
		p.mu.Unlock()
		if empty && len(srv.watches.slots) == 0 && srv.MetricsSnapshot().WatchSlotsInUse == 0 {
			return
		}
		if ctx.Err() != nil {
			t.Fatal("canceled watches still occupy handler or pending slots")
		}
		time.Sleep(time.Millisecond)
	}
}
