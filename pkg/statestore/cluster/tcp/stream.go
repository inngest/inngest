package tcp

import (
	"bufio"
	"context"
	"encoding/binary"
	"errors"
	"io"
	"net"
	"sync"
	"sync/atomic"
	"time"
)

type writeItem struct {
	bp        *[]byte
	n         int
	poolClass int
}

type overloadResp struct {
	msgID uint8
	reqID uint64
}

// overloadQueue buffers pending ErrOverloaded replies for a serverStream up to
// a bounded cap so readLoop never blocks on writeLoop and replies are never
// silently dropped under burst shedding.
type overloadQueue struct {
	mu   sync.Mutex
	q    []overloadResp
	head int
	cap  int
	wake chan struct{}
}

func newOverloadQueue(capLimit int) *overloadQueue {
	return &overloadQueue{
		cap:  capLimit,
		wake: make(chan struct{}, 1),
	}
}

func (oq *overloadQueue) wakeCh() <-chan struct{} {
	if oq == nil {
		return nil
	}
	return oq.wake
}

func (oq *overloadQueue) signalWake() {
	select {
	case oq.wake <- struct{}{}:
	default:
	}
}

// enqueue appends resp unless closed is already closed or the queue has
// reached its hard cap. It reports whether resp was queued and whether the
// queue was saturated.
func (oq *overloadQueue) enqueue(resp overloadResp, closed <-chan struct{}) (queued, saturated bool) {
	oq.mu.Lock()
	select {
	case <-closed:
		oq.mu.Unlock()
		return false, false
	default:
	}
	limit := oq.cap
	if limit <= 0 {
		limit = maxOverloadQueue
	}
	n := len(oq.q) - oq.head
	if n >= limit {
		oq.mu.Unlock()
		return false, true
	}
	if oq.head > 0 && len(oq.q) == cap(oq.q) {
		copy(oq.q, oq.q[oq.head:])
		oq.q = oq.q[:n]
		oq.head = 0
	}
	oq.q = append(oq.q, resp)
	oq.mu.Unlock()
	oq.signalWake()
	return true, false
}

// takeBatch pops up to maxItems queued responses into dst and reports whether
// additional items remain queued.
func (oq *overloadQueue) takeBatch(dst []overloadResp, maxItems int) ([]overloadResp, bool) {
	oq.mu.Lock()
	avail := len(oq.q) - oq.head
	if avail == 0 {
		oq.mu.Unlock()
		return dst[:0], false
	}
	take := min(avail, maxItems)
	dst = append(dst[:0], oq.q[oq.head:oq.head+take]...)
	oq.head += take
	more := oq.head < len(oq.q)
	if !more {
		if cap(oq.q) > 1024 {
			oq.q = nil
		} else {
			oq.q = oq.q[:0]
		}
		oq.head = 0
	}
	oq.mu.Unlock()
	return dst, more
}

func (oq *overloadQueue) clear() {
	if oq == nil {
		return
	}
	oq.mu.Lock()
	oq.q = nil
	oq.head = 0
	oq.mu.Unlock()
}

type reassemblyEntry struct {
	msgID     uint8
	flags     uint8
	totalSize int
	offset    int
	buf       []byte
	bp        *[]byte
	poolClass int
}

// streamBase holds framing, coalesced write buffering, and multi-chunk
// reassembly shared by client and server streams.
type streamBase struct {
	conn           net.Conn
	br             *bufio.Reader
	bw             *bufio.Writer
	lane           uint8
	maxPayload     int
	chunkThreshold int
	chunkSize      int
	readTimeout    time.Duration
	writeTimeout   time.Duration
	writeCh        chan writeItem
	overload       *overloadQueue
	closed         chan struct{}
	stats          *transportStats
	counter        *byteCounter

	// Reusable scratch arrays owned exclusively by the single readLoop goroutine
	// so frame header reads do not escape to the heap.
	readHdr  [frameHeaderSize]byte
	readHint [chunkHintSize]byte
}

func newStreamBase(
	conn net.Conn,
	lane uint8,
	cfg Config,
	stats *transportStats,
) streamBase {
	bufSize := controlBufSize
	writeCap := controlWriteQueueCap
	maxPayload := cfg.MaxSmallFrameBytes
	if lane == laneBulk {
		bufSize = bulkBufSize
		writeCap = bulkWriteQueueCap
		maxPayload = cfg.MaxBulkFrameBytes
	}
	return streamBase{
		conn:           conn,
		br:             bufio.NewReaderSize(conn, bufSize),
		bw:             bufio.NewWriterSize(conn, bufSize),
		lane:           lane,
		maxPayload:     maxPayload,
		chunkThreshold: cfg.BulkChunkThreshold,
		chunkSize:      cfg.BulkChunkSize,
		readTimeout:    cfg.ReadTimeout,
		writeTimeout:   cfg.WriteTimeout,
		writeCh:        make(chan writeItem, writeCap),
		closed:         make(chan struct{}),
		stats:          stats,
		counter:        stats.counter(),
	}
}

// writeLoop drains queued frames into the buffered writer and flushes them in
// coalesced batches so concurrent callers share syscalls without adding an
// artificial batching timer.
func (s *streamBase) writeLoop(failFn func(error)) {
	var lastDeadline time.Time
	refreshEvery := s.writeTimeout / 4
	refreshDeadline := func() {
		if s.writeTimeout > 0 {
			now := time.Now()
			if lastDeadline.IsZero() || now.Sub(lastDeadline) >= refreshEvery {
				_ = s.conn.SetWriteDeadline(now.Add(s.writeTimeout))
				lastDeadline = now
			}
		}
	}

	var overloadBatch []overloadResp
	overloadWake := s.overload.wakeCh()
	if overloadWake != nil {
		overloadBatch = make([]overloadResp, 0, 64)
	}

	drainOverloads := func(maxItems int) (int, error) {
		var more bool
		overloadBatch, more = s.overload.takeBatch(overloadBatch, maxItems)
		if more {
			s.overload.signalWake()
		}
		if len(overloadBatch) == 0 {
			return 0, nil
		}
		refreshDeadline()
		for _, ov := range overloadBatch {
			if err := s.writeOverloaded(ov); err != nil {
				return 0, err
			}
		}
		return len(overloadBatch), nil
	}

	for {
		select {
		case <-s.closed:
			return
		default:
		}

		// Prioritize one bounded batch of overload replies before blocking so
		// rejected callers fail fast without starving normal responses on writeCh.
		wrote := 0
		if overloadWake != nil {
			select {
			case <-overloadWake:
				n, err := drainOverloads(64)
				if err != nil {
					failFn(broken(err))
					return
				}
				wrote += n
			default:
			}
		}

		if wrote == 0 {
			select {
			case item := <-s.writeCh:
				refreshDeadline()
				if err := s.writeOne(item); err != nil {
					failFn(broken(err))
					return
				}
				wrote = 1
			case <-overloadWake:
				n, err := drainOverloads(64)
				if err != nil {
					failFn(broken(err))
					return
				}
				wrote += n
			case <-s.closed:
				return
			}
		}

		for drained := 0; drained < 64; drained++ {
			select {
			case next := <-s.writeCh:
				if wrote == 0 {
					refreshDeadline()
				}
				if err := s.writeOne(next); err != nil {
					failFn(broken(err))
					return
				}
				wrote++
			default:
				goto flush
			}
		}
	flush:
		if wrote > 0 {
			if err := s.bw.Flush(); err != nil {
				failFn(broken(err))
				return
			}
		}
	}
}

func (s *streamBase) writeOne(item writeItem) error {
	data := (*item.bp)[:item.n]
	_, err := s.bw.Write(data)
	putFrameBuf(item.bp, item.poolClass)
	if err != nil {
		return err
	}
	s.counter.sent.Add(int64(item.n))
	return nil
}

func (s *streamBase) writeOverloaded(resp overloadResp) error {
	var hdr [frameHeaderSize]byte
	encodeFrameHeader(hdr[:], len(errOverloadedBytes), resp.msgID, resp.reqID, flagResponse|flagError)
	if _, err := s.bw.Write(hdr[:]); err != nil {
		return err
	}
	if _, err := s.bw.Write(errOverloadedBytes); err != nil {
		return err
	}
	s.counter.sent.Add(int64(frameHeaderSize + len(errOverloadedBytes)))
	return nil
}

// enqueueMessage frames payload as either a single frame or a sequence of bulk
// chunks and queues them onto writeCh. It reports whether at least one frame
// was queued on the stream before any error occurred.
func (s *streamBase) enqueueMessage(
	ctx context.Context,
	msgID uint8,
	reqID uint64,
	baseFlags uint8,
	payload []byte,
	streamErrFn func() error,
	failFn func(error),
) (bool, error) {
	if s.lane == laneControl || len(payload) <= s.chunkThreshold {
		select {
		case <-s.closed:
			return false, streamErrFn()
		case <-ctx.Done():
			return false, ctx.Err()
		default:
		}

		total := frameHeaderSize + len(payload)
		bp, class := getFrameBuf(total)
		b := (*bp)[:total]
		encodeFrameHeader(b, len(payload), msgID, reqID, baseFlags)
		copy(b[frameHeaderSize:], payload)

		select {
		case s.writeCh <- writeItem{bp: bp, n: total, poolClass: class}:
			return true, nil
		case <-s.closed:
			putFrameBuf(bp, class)
			return false, streamErrFn()
		case <-ctx.Done():
			putFrameBuf(bp, class)
			return false, ctx.Err()
		}
	}

	totalPayload := len(payload)
	chunkSize := s.chunkSize
	sentAny := false

	for offset := 0; offset < totalPayload; {
		select {
		case <-s.closed:
			return sentAny, streamErrFn()
		case <-ctx.Done():
			if sentAny {
				s.enqueueChunkCancel(msgID, reqID, baseFlags, failFn)
			}
			return sentAny, ctx.Err()
		default:
		}
		end := offset + chunkSize
		if end > totalPayload {
			end = totalPayload
		}
		isFirst := offset == 0
		isFinal := end == totalPayload
		flags := baseFlags | flagChunk
		if isFinal {
			flags |= flagFinalChunk
		}

		chunkData := payload[offset:end]
		bodyLen := len(chunkData)
		if isFirst {
			bodyLen += chunkHintSize
		}

		total := frameHeaderSize + bodyLen
		bp, class := getFrameBuf(total)
		b := (*bp)[:total]
		encodeFrameHeader(b, bodyLen, msgID, reqID, flags)
		if isFirst {
			binary.BigEndian.PutUint32(b[frameHeaderSize:frameHeaderSize+chunkHintSize], uint32(totalPayload))
			copy(b[frameHeaderSize+chunkHintSize:], chunkData)
		} else {
			copy(b[frameHeaderSize:], chunkData)
		}

		select {
		case s.writeCh <- writeItem{bp: bp, n: total, poolClass: class}:
			sentAny = true
			s.stats.chunksSent.Add(1)
		case <-s.closed:
			putFrameBuf(bp, class)
			return sentAny, streamErrFn()
		case <-ctx.Done():
			putFrameBuf(bp, class)
			if sentAny {
				s.enqueueChunkCancel(msgID, reqID, baseFlags, failFn)
			}
			return sentAny, ctx.Err()
		}
		offset = end
	}
	return true, nil
}

// enqueueChunkCancel notifies the peer to release partial chunk reassembly
// state when a multi-chunk sender is canceled mid-transfer. If writeCh remains
// saturated past chunkCancelTimeout, it fails the stream so the peer receives
// EOF and frees all reassembly buffers rather than leaking them.
func (s *streamBase) enqueueChunkCancel(msgID uint8, reqID uint64, baseFlags uint8, failFn func(error)) {
	select {
	case <-s.closed:
		return
	default:
	}

	bp, class := getFrameBuf(frameHeaderSize)
	b := (*bp)[:frameHeaderSize]
	encodeFrameHeader(b, 0, msgID, reqID, baseFlags|flagChunk|flagFinalChunk|flagCancel)

	select {
	case s.writeCh <- writeItem{bp: bp, n: frameHeaderSize, poolClass: class}:
		s.stats.cancelFramesSent.Add(1)
		return
	case <-s.closed:
		putFrameBuf(bp, class)
		return
	default:
	}

	timer := acquireTimer(chunkCancelTimeout)
	defer releaseTimer(timer)
	select {
	case s.writeCh <- writeItem{bp: bp, n: frameHeaderSize, poolClass: class}:
		s.stats.cancelFramesSent.Add(1)
	case <-s.closed:
		putFrameBuf(bp, class)
	case <-timer.C:
		putFrameBuf(bp, class)
		if failFn != nil {
			failFn(ErrStreamBroken)
		}
	}
}

// enqueueReqCancel sends a best-effort non-chunk cancel frame so the peer
// cancels the in-flight handler context for reqID and releases its handler slot
// promptly when the caller's context expires. Unlike enqueueChunkCancel, a
// saturated writeCh drops the notification without tearing down the stream.
func (s *streamBase) enqueueReqCancel(msgID uint8, reqID uint64) {
	select {
	case <-s.closed:
		return
	default:
	}

	bp, class := getFrameBuf(frameHeaderSize)
	b := (*bp)[:frameHeaderSize]
	encodeFrameHeader(b, 0, msgID, reqID, flagCancel)

	select {
	case s.writeCh <- writeItem{bp: bp, n: frameHeaderSize, poolClass: class}:
		s.stats.cancelFramesSent.Add(1)
		return
	case <-s.closed:
		putFrameBuf(bp, class)
		return
	default:
	}

	timer := acquireTimer(chunkCancelTimeout)
	defer releaseTimer(timer)
	select {
	case s.writeCh <- writeItem{bp: bp, n: frameHeaderSize, poolClass: class}:
		s.stats.cancelFramesSent.Add(1)
	case <-s.closed:
		putFrameBuf(bp, class)
	case <-timer.C:
		putFrameBuf(bp, class)
	}
}

func (s *streamBase) readHeader(hasReassembly bool) error {
	if hasReassembly {
		needDeadline := s.readTimeout > 0 && s.br.Buffered() < len(s.readHdr)
		if needDeadline {
			_ = s.conn.SetReadDeadline(time.Now().Add(s.readTimeout))
		}
		_, err := io.ReadFull(s.br, s.readHdr[:])
		if needDeadline {
			_ = s.conn.SetReadDeadline(time.Time{})
		}
		if err != nil {
			if err == io.EOF {
				return broken(io.ErrUnexpectedEOF)
			}
			return broken(err)
		}
		return nil
	}

	// Idle stream with no active partial reassembly: block without a read
	// deadline until the first byte arrives so pooled streams stay alive, then
	// enforce readTimeout if only a partial frame header was received.
	n, err := s.br.Read(s.readHdr[:])
	if n == len(s.readHdr) {
		return nil
	}
	if err != nil {
		if err == io.EOF {
			if n == 0 {
				return io.EOF
			}
			return broken(io.ErrUnexpectedEOF)
		}
		return broken(err)
	}
	return s.readBody(s.readHdr[n:])
}

func (s *streamBase) readBody(dst []byte) error {
	if len(dst) == 0 {
		return nil
	}
	needDeadline := s.readTimeout > 0 && s.br.Buffered() < len(dst)
	if needDeadline {
		_ = s.conn.SetReadDeadline(time.Now().Add(s.readTimeout))
	}
	_, err := io.ReadFull(s.br, dst)
	if needDeadline {
		_ = s.conn.SetReadDeadline(time.Time{})
	}
	if err != nil {
		return broken(err)
	}
	return nil
}

func (s *streamBase) discardBody(n int) error {
	if n <= 0 {
		return nil
	}
	needDeadline := s.readTimeout > 0 && s.br.Buffered() < n
	if needDeadline {
		_ = s.conn.SetReadDeadline(time.Now().Add(s.readTimeout))
	}
	discarded, err := s.br.Discard(n)
	if needDeadline {
		_ = s.conn.SetReadDeadline(time.Time{})
	}
	if err != nil {
		return broken(err)
	}
	if discarded != n {
		return broken(io.ErrUnexpectedEOF)
	}
	return nil
}

// readNextMessage reads frames until a complete logical message (single frame
// or final chunk) is assembled. For chunked messages whose reassembly buffer
// was allocated from bulkRecvPools, bufPtr and poolClass are returned so the
// caller can recycle the buffer once done with payload.
//
// When canAccept returns false, readNextMessage drains the incoming frame body
// without allocating payload memory, notifies onReject once the logical message
// is drained, and continues reading so cancel and priority frames behind an
// overloaded burst are never blocked.
func (s *streamBase) readNextMessage(
	reassembly map[uint64]*reassemblyEntry,
	reassemblyBytes *int,
	rejectedChunks map[uint64]int,
	expectResponse bool,
	canAccept func(msgID uint8, incomingBytes int) bool,
	onReject func(msgID uint8, reqID uint64),
) (msgID uint8, reqID uint64, flags uint8, payload []byte, bufPtr *[]byte, poolClass int, err error) {
	maxReassembly := max(4*s.maxPayload, 160<<20)

	for {
		if err = s.readHeader(len(reassembly) > 0 || len(rejectedChunks) > 0); err != nil {
			return 0, 0, 0, nil, nil, -1, err
		}

		frameLen := binary.BigEndian.Uint32(s.readHdr[0:4])
		if frameLen < frameMetaSize {
			return 0, 0, 0, nil, nil, -1, broken(errors.New("tcp: frame shorter than header metadata"))
		}
		rawBodyLen := uint64(frameLen) - frameMetaSize
		if rawBodyLen > uint64(s.maxPayload) {
			return 0, 0, 0, nil, nil, -1, ErrFrameTooLarge
		}
		bodyLen := int(rawBodyLen)
		msgID = s.readHdr[4]
		reqID = binary.BigEndian.Uint64(s.readHdr[5:13])
		flags = s.readHdr[13]

		isResp := flags&flagResponse != 0
		if isResp != expectResponse {
			return 0, 0, 0, nil, nil, -1, broken(errors.New("tcp: unexpected frame direction flag"))
		}

		if flags&flagChunk == 0 {
			if flags&flagCancel != 0 {
				if bodyLen > 0 || expectResponse {
					return 0, 0, 0, nil, nil, -1, broken(errors.New("tcp: cancel frame must be empty request"))
				}
				s.counter.received.Add(int64(frameLenSize + frameLen))
				s.stats.cancelFramesRecv.Add(1)
				return msgID, reqID, flags, nil, nil, -1, nil
			}
			if canAccept != nil && !canAccept(msgID, bodyLen) {
				if bodyLen > 0 {
					if err = s.discardBody(bodyLen); err != nil {
						return 0, 0, 0, nil, nil, -1, err
					}
				}
				s.counter.received.Add(int64(frameLenSize + frameLen))
				if onReject != nil {
					onReject(msgID, reqID)
				}
				select {
				case <-s.closed:
					return 0, 0, 0, nil, nil, -1, ErrStreamBroken
				default:
				}
				continue
			}
			var body []byte
			if bodyLen > 0 {
				body = make([]byte, bodyLen)
				if err = s.readBody(body); err != nil {
					return 0, 0, 0, nil, nil, -1, err
				}
			}
			s.counter.received.Add(int64(frameLenSize + frameLen))
			return msgID, reqID, flags, body, nil, -1, nil
		}

		// Multi-chunk transfers are only allowed on bulk streams so control
		// streams cannot accumulate partial reassembly buffers.
		if s.lane == laneControl {
			return 0, 0, 0, nil, nil, -1, ErrFrameTooLarge
		}

		s.stats.chunksRecv.Add(1)

		if flags&flagCancel != 0 {
			if bodyLen > 0 {
				return 0, 0, 0, nil, nil, -1, broken(errors.New("tcp: cancel frame must be empty"))
			}
			s.counter.received.Add(int64(frameLenSize + frameLen))
			s.stats.cancelFramesRecv.Add(1)
			if entry, ok := reassembly[reqID]; ok {
				*reassemblyBytes -= entry.totalSize
				putBulkRecvBuf(entry.bp, entry.poolClass)
				delete(reassembly, reqID)
			}
			delete(rejectedChunks, reqID)
			continue
		}

		if rem, rejected := rejectedChunks[reqID]; rejected {
			if bodyLen == 0 && flags&flagFinalChunk == 0 {
				return 0, 0, 0, nil, nil, -1, broken(errors.New("tcp: empty non-final chunk frame"))
			}
			if bodyLen > rem {
				return 0, 0, 0, nil, nil, -1, ErrFrameTooLarge
			}
			if bodyLen > 0 {
				if err = s.discardBody(bodyLen); err != nil {
					return 0, 0, 0, nil, nil, -1, err
				}
			}
			s.counter.received.Add(int64(frameLenSize + frameLen))
			if flags&flagFinalChunk != 0 {
				delete(rejectedChunks, reqID)
				if onReject != nil {
					onReject(msgID, reqID)
				}
				select {
				case <-s.closed:
					return 0, 0, 0, nil, nil, -1, ErrStreamBroken
				default:
				}
			} else {
				rejectedChunks[reqID] = rem - bodyLen
			}
			continue
		}

		entry, exists := reassembly[reqID]
		if !exists {
			if bodyLen < chunkHintSize {
				return 0, 0, 0, nil, nil, -1, broken(errors.New("tcp: first chunk missing total-size hint"))
			}
			if err = s.readBody(s.readHint[:]); err != nil {
				return 0, 0, 0, nil, nil, -1, err
			}
			rawTotal := uint64(binary.BigEndian.Uint32(s.readHint[:]))
			firstDataLen := bodyLen - chunkHintSize
			if rawTotal == 0 {
				return 0, 0, 0, nil, nil, -1, broken(errors.New("tcp: chunk total-size hint must be positive"))
			}
			if rawTotal > uint64(s.maxPayload) || rawTotal < uint64(firstDataLen) {
				return 0, 0, 0, nil, nil, -1, ErrFrameTooLarge
			}
			if firstDataLen == 0 && flags&flagFinalChunk == 0 {
				return 0, 0, 0, nil, nil, -1, broken(errors.New("tcp: empty non-final chunk frame"))
			}

			if flags&flagFinalChunk != 0 {
				if canAccept != nil && !canAccept(msgID, firstDataLen) {
					if firstDataLen > 0 {
						if err = s.discardBody(firstDataLen); err != nil {
							return 0, 0, 0, nil, nil, -1, err
						}
					}
					s.counter.received.Add(int64(frameLenSize + frameLen))
					if onReject != nil {
						onReject(msgID, reqID)
					}
					select {
					case <-s.closed:
						return 0, 0, 0, nil, nil, -1, ErrStreamBroken
					default:
					}
					continue
				}
				var buf []byte
				if firstDataLen > 0 {
					buf = make([]byte, firstDataLen)
					if err = s.readBody(buf); err != nil {
						return 0, 0, 0, nil, nil, -1, err
					}
				}
				s.counter.received.Add(int64(frameLenSize + frameLen))
				return msgID, reqID, flags, buf, nil, -1, nil
			}

			totalSize := int(rawTotal)
			if canAccept != nil && !canAccept(msgID, totalSize) {
				if len(rejectedChunks) >= maxRejectedChunks {
					return 0, 0, 0, nil, nil, -1, ErrFrameTooLarge
				}
				if firstDataLen > 0 {
					if err = s.discardBody(firstDataLen); err != nil {
						return 0, 0, 0, nil, nil, -1, err
					}
				}
				s.counter.received.Add(int64(frameLenSize + frameLen))
				rejectedChunks[reqID] = totalSize - firstDataLen
				continue
			}

			if len(reassembly) >= maxActiveReassemblies {
				return 0, 0, 0, nil, nil, -1, ErrFrameTooLarge
			}
			if *reassemblyBytes+totalSize > maxReassembly {
				return 0, 0, 0, nil, nil, -1, ErrFrameTooLarge
			}

			bp, cls := getBulkRecvBuf(totalSize)
			buf := (*bp)[:totalSize]
			if firstDataLen > 0 {
				if err = s.readBody(buf[:firstDataLen]); err != nil {
					putBulkRecvBuf(bp, cls)
					return 0, 0, 0, nil, nil, -1, err
				}
			}
			s.counter.received.Add(int64(frameLenSize + frameLen))

			reassembly[reqID] = &reassemblyEntry{
				msgID:     msgID,
				flags:     flags,
				totalSize: totalSize,
				offset:    firstDataLen,
				buf:       buf,
				bp:        bp,
				poolClass: cls,
			}
			*reassemblyBytes += totalSize
			continue
		}

		if bodyLen == 0 && flags&flagFinalChunk == 0 {
			return 0, 0, 0, nil, nil, -1, broken(errors.New("tcp: empty non-final chunk frame"))
		}
		if entry.offset+bodyLen > entry.totalSize || entry.offset+bodyLen > s.maxPayload {
			return 0, 0, 0, nil, nil, -1, ErrFrameTooLarge
		}
		if bodyLen > 0 {
			if err = s.readBody(entry.buf[entry.offset : entry.offset+bodyLen]); err != nil {
				return 0, 0, 0, nil, nil, -1, err
			}
		}
		entry.offset += bodyLen
		s.counter.received.Add(int64(frameLenSize + frameLen))

		if flags&flagFinalChunk != 0 {
			*reassemblyBytes -= entry.totalSize
			delete(reassembly, reqID)
			return entry.msgID, reqID, entry.flags | (flags & flagError), entry.buf[:entry.offset], entry.bp, entry.poolClass, nil
		}
	}
}

type callResult struct {
	msgID     uint8
	payload   []byte
	bp        *[]byte
	poolClass int
	err       error
}

type pendingCall struct {
	ch chan callResult
}

var waiterPool = sync.Pool{
	New: func() any {
		return &pendingCall{ch: make(chan callResult, 1)}
	},
}

// clientStream multiplexes concurrent RPCs over a single pooled TCP stream,
// matching out-of-order responses by reqID.
type clientStream struct {
	streamBase

	nextReqID atomic.Uint64
	failed    atomic.Bool

	pendingMu sync.Mutex
	failedErr error
	pending   map[uint64]*pendingCall
}

func newClientStream(conn net.Conn, lane uint8, cfg Config, stats *transportStats, wg *sync.WaitGroup) *clientStream {
	cs := &clientStream{
		streamBase: newStreamBase(conn, lane, cfg, stats),
		pending:    make(map[uint64]*pendingCall, 32),
	}
	stats.connections.Add(1)
	wg.Add(2)
	go func() {
		defer wg.Done()
		cs.writeLoop(cs.fail)
	}()
	go func() {
		defer wg.Done()
		cs.readLoop()
	}()
	return cs
}

func (cs *clientStream) isFailed() bool {
	return cs.failed.Load()
}

func (cs *clientStream) err() error {
	cs.pendingMu.Lock()
	err := cs.failedErr
	cs.pendingMu.Unlock()
	if err == nil {
		return ErrStreamBroken
	}
	return err
}

func (cs *clientStream) fail(err error) {
	if err == nil {
		err = ErrStreamBroken
	}
	cs.pendingMu.Lock()
	if cs.failedErr != nil {
		cs.pendingMu.Unlock()
		return
	}
	cs.failedErr = err
	cs.failed.Store(true)
	for id, w := range cs.pending {
		w.ch <- callResult{err: err}
		delete(cs.pending, id)
	}
	cs.pendingMu.Unlock()

	if !errors.Is(err, ErrClosed) {
		cs.stats.errors.Add(1)
	}
	cs.stats.connections.Add(-1)
	close(cs.closed)
	_ = cs.conn.Close()
}

func (cs *clientStream) readLoop() {
	reassembly := make(map[uint64]*reassemblyEntry)
	defer func() {
		for _, entry := range reassembly {
			putBulkRecvBuf(entry.bp, entry.poolClass)
		}
	}()
	reassemblyBytes := 0
	for {
		msgID, reqID, flags, payload, bp, poolClass, err := cs.readNextMessage(reassembly, &reassemblyBytes, nil, true, nil, nil)
		if err != nil {
			if err == io.EOF {
				cs.fail(broken(io.EOF))
				return
			}
			cs.fail(err)
			return
		}

		res := callResult{msgID: msgID, payload: payload, bp: bp, poolClass: poolClass}
		if flags&flagError != 0 {
			res.payload = nil
			res.err = decodeRemoteError(payload)
			putBulkRecvBuf(bp, poolClass)
			res.bp = nil
			res.poolClass = -1
		}

		cs.pendingMu.Lock()
		w, ok := cs.pending[reqID]
		if ok {
			delete(cs.pending, reqID)
			w.ch <- res
		}
		cs.pendingMu.Unlock()
		if !ok {
			putBulkRecvBuf(res.bp, res.poolClass)
		}
	}
}

func (cs *clientStream) cancelPending(reqID uint64, w *pendingCall) bool {
	cs.pendingMu.Lock()
	if cur, ok := cs.pending[reqID]; ok && cur == w {
		delete(cs.pending, reqID)
		cs.pendingMu.Unlock()
		waiterPool.Put(w)
		return true
	}
	cs.pendingMu.Unlock()
	// readLoop already delivered into w.ch while holding pendingMu; recycle
	// any pooled bulk receive buffer since this caller is abandoning the call.
	select {
	case res := <-w.ch:
		putBulkRecvBuf(res.bp, res.poolClass)
	default:
	}
	return false
}

func (cs *clientStream) call(ctx context.Context, msgID uint8, payload []byte, wantPooled bool) (uint8, []byte, func(), bool, error) {
	w := waiterPool.Get().(*pendingCall)

	cs.pendingMu.Lock()
	if cs.failedErr != nil {
		err := cs.failedErr
		cs.pendingMu.Unlock()
		waiterPool.Put(w)
		return 0, nil, noopRelease, false, err
	}
	reqID := cs.nextReqID.Add(1)
	cs.pending[reqID] = w
	cs.pendingMu.Unlock()

	sentAny, err := cs.enqueueMessage(ctx, msgID, reqID, 0, payload, cs.err, cs.fail)
	if err != nil {
		cs.cancelPending(reqID, w)
		return 0, nil, noopRelease, sentAny, err
	}

	_, hasDeadline := ctx.Deadline()
	if !hasDeadline && cs.readTimeout > 0 {
		timer := acquireTimer(cs.readTimeout)
		select {
		case res := <-w.ch:
			releaseTimer(timer)
			waiterPool.Put(w)
			release := noopRelease
			if wantPooled {
				release = makeBulkRelease(res.bp, res.poolClass)
			}
			return res.msgID, res.payload, release, true, res.err
		case <-ctx.Done():
			releaseTimer(timer)
			if cs.cancelPending(reqID, w) {
				cs.enqueueReqCancel(msgID, reqID)
			}
			return 0, nil, noopRelease, true, ctx.Err()
		case <-timer.C:
			releaseTimer(timer)
			if cs.cancelPending(reqID, w) {
				cs.enqueueReqCancel(msgID, reqID)
			}
			return 0, nil, noopRelease, true, context.DeadlineExceeded
		}
	}

	select {
	case res := <-w.ch:
		waiterPool.Put(w)
		release := noopRelease
		if wantPooled {
			release = makeBulkRelease(res.bp, res.poolClass)
		}
		return res.msgID, res.payload, release, true, res.err
	case <-ctx.Done():
		if cs.cancelPending(reqID, w) {
			cs.enqueueReqCancel(msgID, reqID)
		}
		return 0, nil, noopRelease, true, ctx.Err()
	}
}

// pendingBudget bounds queued requests waiting for a handler semaphore slot.
type pendingBudget struct {
	mu       sync.Mutex
	count    int
	bytes    int
	maxCount int
	maxBytes int
}

func (b *pendingBudget) hasCapacity(cost int) bool {
	b.mu.Lock()
	ok := b.count == 0 || (b.count < b.maxCount && b.bytes+cost <= b.maxBytes)
	b.mu.Unlock()
	return ok
}

func (b *pendingBudget) tryAcquire(cost int) bool {
	b.mu.Lock()
	defer b.mu.Unlock()
	if b.count == 0 || (b.count < b.maxCount && b.bytes+cost <= b.maxBytes) {
		b.count++
		b.bytes += cost
		return true
	}
	return false
}

func (b *pendingBudget) release(cost int) {
	b.mu.Lock()
	b.count--
	b.bytes -= cost
	b.mu.Unlock()
}

// serverStream handles full-duplex request reading, concurrent handler
// execution, and serialized response writing for an accepted TCP connection.
type serverStream struct {
	streamBase

	handler        Handler
	handlerSem     chan struct{}
	replHandlerSem chan struct{}
	ctx            context.Context
	cancel         context.CancelFunc
	onClose        func(*serverStream)

	inFlightMu sync.Mutex
	inFlight   map[uint64]context.CancelFunc

	normalPending pendingBudget
	replPending   pendingBudget

	closeOnce  sync.Once
	handlersWG sync.WaitGroup
}

func newServerStream(
	conn net.Conn,
	lane uint8,
	cfg Config,
	stats *transportStats,
	handler Handler,
	handlerSem chan struct{},
	replHandlerSem chan struct{},
	onClose func(*serverStream),
	wg *sync.WaitGroup,
) *serverStream {
	maxPendingCount := max(256, cap(handlerSem))
	maxPendingBytes := max(4<<20, 16*cfg.MaxSmallFrameBytes)
	if lane == laneBulk {
		maxPendingBytes = max(8<<20, cfg.MaxBulkFrameBytes/4)
	}
	replMaxPendingCount := maxPendingCount
	if replHandlerSem != nil {
		replMaxPendingCount = max(256, cap(replHandlerSem))
	}
	base := newStreamBase(conn, lane, cfg, stats)
	base.overload = newOverloadQueue(maxOverloadQueue)
	// Use a stream-scoped context rather than the transport's base context so
	// Transport.Close() can close the socket before canceling in-flight handlers.
	// Attach base.maxPayload once per stream to avoid per-request allocations.
	ctx, cancel := context.WithCancel(withMaxResponseBytes(context.Background(), base.maxPayload))
	ss := &serverStream{
		streamBase:     base,
		handler:        handler,
		handlerSem:     handlerSem,
		replHandlerSem: replHandlerSem,
		ctx:            ctx,
		cancel:         cancel,
		onClose:        onClose,
		inFlight:       make(map[uint64]context.CancelFunc, 16),
		normalPending: pendingBudget{
			maxCount: maxPendingCount,
			maxBytes: maxPendingBytes,
		},
		replPending: pendingBudget{
			maxCount: replMaxPendingCount,
			maxBytes: maxPendingBytes,
		},
	}
	stats.connections.Add(1)
	wg.Add(2)
	go func() {
		defer wg.Done()
		ss.writeLoop(ss.fail)
	}()
	go func() {
		defer wg.Done()
		ss.readLoop()
	}()
	return ss
}

func (ss *serverStream) registerInFlight(reqID uint64, cancel context.CancelFunc) {
	ss.inFlightMu.Lock()
	if prev, ok := ss.inFlight[reqID]; ok {
		prev()
	}
	ss.inFlight[reqID] = cancel
	ss.inFlightMu.Unlock()
}

func (ss *serverStream) cancelInFlight(reqID uint64) {
	ss.inFlightMu.Lock()
	cancel, ok := ss.inFlight[reqID]
	if ok {
		delete(ss.inFlight, reqID)
	}
	ss.inFlightMu.Unlock()
	if ok {
		cancel()
	}
}

func (ss *serverStream) finishInFlight(reqID uint64, cancel context.CancelFunc) {
	ss.inFlightMu.Lock()
	delete(ss.inFlight, reqID)
	ss.inFlightMu.Unlock()
	cancel()
}

func (ss *serverStream) fail(err error) {
	ss.closeOnce.Do(func() {
		if err != nil && !errors.Is(err, io.EOF) && !errors.Is(err, ErrClosed) {
			ss.stats.errors.Add(1)
		}
		// Mark the stream closed and close the socket before canceling handler
		// contexts so handlers exiting on ctx.Done() cannot race error responses
		// onto a dying connection.
		close(ss.closed)
		ss.overload.clear()
		_ = ss.conn.Close()
		ss.cancel()
		ss.stats.connections.Add(-1)
		if ss.onClose != nil {
			ss.onClose(ss)
		}
	})
}

func (ss *serverStream) closeStream() {
	ss.fail(ErrClosed)
}

func (ss *serverStream) err() error {
	return ErrStreamBroken
}

func (ss *serverStream) selectHandlerPool(msgID uint8) (chan struct{}, *pendingBudget) {
	if ss.replHandlerSem != nil {
		if ss.lane == laneControl {
			if isPriorityControlMsg(msgID) {
				return ss.replHandlerSem, &ss.replPending
			}
		} else if isPriorityBulkMsg(msgID) {
			return ss.replHandlerSem, &ss.replPending
		}
	}
	return ss.handlerSem, &ss.normalPending
}

func (ss *serverStream) canAcceptRequest(msgID uint8, incomingBytes int) bool {
	sem, budget := ss.selectHandlerPool(msgID)
	if len(sem) < cap(sem) {
		return true
	}
	return budget.hasCapacity(incomingBytes)
}

func (ss *serverStream) enqueueOverloaded(msgID uint8, reqID uint64) {
	select {
	case <-ss.closed:
		return
	default:
	}
	ss.stats.errors.Add(1)
	ss.stats.overloaded.Add(1)
	_, saturated := ss.overload.enqueue(overloadResp{msgID: msgID, reqID: reqID}, ss.closed)
	if saturated {
		// Peer is not draining overload replies quickly enough to stay within
		// the per-stream cap; fail the stream so waiting callers get a
		// transport error instead of hanging until RPC timeout.
		ss.fail(ErrStreamBroken)
	}
}

func (ss *serverStream) startHandler(sem chan struct{}, msgID uint8, reqID uint64, payload []byte, bp *[]byte, poolClass int) {
	reqCtx, reqCancel := context.WithCancel(ss.ctx)
	ss.registerInFlight(reqID, reqCancel)
	ss.handlersWG.Add(1)
	go ss.handleRequest(reqCtx, reqCancel, sem, msgID, reqID, payload, bp, poolClass)
}

func (ss *serverStream) enqueueOrHandle(sem chan struct{}, budget *pendingBudget, msgID uint8, reqID uint64, payload []byte, bp *[]byte, poolClass int) bool {
	select {
	case <-ss.closed:
		putBulkRecvBuf(bp, poolClass)
		return false
	default:
	}

	select {
	case sem <- struct{}{}:
		ss.startHandler(sem, msgID, reqID, payload, bp, poolClass)
		return true
	default:
	}

	// Semaphore is saturated: queue the request in a bounded waiter so readLoop
	// stays free to read incoming flagCancel and priority frames. When the
	// pending budget is exhausted, reject immediately rather than blocking readLoop.
	cost := len(payload)
	if budget.tryAcquire(cost) {
		reqCtx, reqCancel := context.WithCancel(ss.ctx)
		ss.registerInFlight(reqID, reqCancel)
		ss.handlersWG.Add(1)
		go ss.waitAndHandleRequest(reqCtx, reqCancel, sem, budget, msgID, reqID, payload, bp, poolClass, cost)
		return true
	}

	putBulkRecvBuf(bp, poolClass)
	ss.enqueueOverloaded(msgID, reqID)
	return true
}

func (ss *serverStream) waitAndHandleRequest(
	reqCtx context.Context,
	reqCancel context.CancelFunc,
	sem chan struct{},
	budget *pendingBudget,
	msgID uint8,
	reqID uint64,
	payload []byte,
	bp *[]byte,
	poolClass int,
	pendingCost int,
) {
	select {
	case sem <- struct{}{}:
		budget.release(pendingCost)
		ss.handleRequest(reqCtx, reqCancel, sem, msgID, reqID, payload, bp, poolClass)
	case <-reqCtx.Done():
		budget.release(pendingCost)
		ss.finishInFlight(reqID, reqCancel)
		putBulkRecvBuf(bp, poolClass)
		ss.handlersWG.Done()
	}
}

func (ss *serverStream) readLoop() {
	defer ss.handlersWG.Wait()

	reassembly := make(map[uint64]*reassemblyEntry)
	defer func() {
		for _, entry := range reassembly {
			putBulkRecvBuf(entry.bp, entry.poolClass)
		}
	}()
	rejectedChunks := make(map[uint64]int)
	reassemblyBytes := 0
	canAccept := ss.canAcceptRequest
	onReject := ss.enqueueOverloaded
	for {
		msgID, reqID, flags, payload, bp, poolClass, err := ss.readNextMessage(reassembly, &reassemblyBytes, rejectedChunks, false, canAccept, onReject)
		if err != nil {
			ss.fail(err)
			return
		}
		if flags&flagCancel != 0 {
			ss.cancelInFlight(reqID)
			continue
		}

		sem, budget := ss.selectHandlerPool(msgID)
		if !ss.enqueueOrHandle(sem, budget, msgID, reqID, payload, bp, poolClass) {
			return
		}
	}
}

func (ss *serverStream) handleRequest(reqCtx context.Context, reqCancel context.CancelFunc, sem chan struct{}, msgID uint8, reqID uint64, payload []byte, bp *[]byte, poolClass int) {
	defer func() {
		ss.finishInFlight(reqID, reqCancel)
		putBulkRecvBuf(bp, poolClass)
		<-sem
		ss.handlersWG.Done()
	}()

	if reqCtx.Err() != nil {
		return
	}

	respMsgID, respPayload, err := ss.handler(reqCtx, msgID, payload)
	if reqCtx.Err() != nil {
		return
	}
	if err != nil {
		ss.stats.errors.Add(1)
		errBytes := []byte(err.Error())
		limit := min(ss.maxPayload, maxErrorPayloadBytes)
		if len(errBytes) > limit {
			errBytes = errBytes[:limit]
		}
		_, _ = ss.enqueueMessage(ss.ctx, msgID, reqID, flagResponse|flagError, errBytes, ss.err, ss.fail)
		return
	}

	if len(respPayload) > ss.maxPayload {
		ss.stats.errors.Add(1)
		errBytes := []byte(ErrFrameTooLarge.Error())
		_, _ = ss.enqueueMessage(ss.ctx, msgID, reqID, flagResponse|flagError, errBytes, ss.err, ss.fail)
		return
	}

	_, _ = ss.enqueueMessage(ss.ctx, respMsgID, reqID, flagResponse, respPayload, ss.err, ss.fail)
}
