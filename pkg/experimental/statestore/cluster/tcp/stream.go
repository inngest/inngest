package tcp

import (
	"bufio"
	"context"
	"encoding/binary"
	"errors"
	"io"
	"log/slog"
	"net"
	"sync"
	"sync/atomic"
	"time"

	"github.com/inngest/inngest/pkg/logger"
)

type writeItem struct {
	bp        *[]byte
	n         int
	poolClass int
	reqID     uint64
	isChunk   bool
	isFinal   bool
	isCancel  bool
}

type reqWriteState uint8

const (
	reqStateNone reqWriteState = iota
	reqStateWireStarted
	reqStateWireDone
)

// clientWriteQueue replaces a raw channel on clientStream so cancels never
// overtake their own unsent frames/chunks while still jumping ahead of other
// requests' queued bulk frames.
type clientWriteQueue struct {
	mu         sync.Mutex
	data       []writeItem
	dataHead   int
	dataCap    int
	cancels    []writeItem
	cancelHead int
	cancelCap  int
	reqState   map[uint64]reqWriteState
	canceled   map[uint64]bool
	closed     bool
	wake       chan struct{}
	spaceCh    chan struct{}
}

func newClientWriteQueue(dataCap, cancelCap int) *clientWriteQueue {
	if dataCap <= 0 {
		dataCap = controlWriteQueueCap
	}
	if cancelCap <= 0 {
		cancelCap = maxCancelQueueCap
	}
	return &clientWriteQueue{
		dataCap:   dataCap,
		cancelCap: cancelCap,
		reqState:  make(map[uint64]reqWriteState, 32),
		canceled:  make(map[uint64]bool, 8),
		wake:      make(chan struct{}, 1),
	}
}

func (q *clientWriteQueue) wakeCh() <-chan struct{} {
	return q.wake
}

func (q *clientWriteQueue) signalWake() {
	select {
	case q.wake <- struct{}{}:
	default:
	}
}

func (q *clientWriteQueue) signalSpaceLocked() {
	if q.spaceCh != nil {
		close(q.spaceCh)
		q.spaceCh = nil
	}
}

func (q *clientWriteQueue) pushDataLocked(item writeItem) {
	n := len(q.data) - q.dataHead
	if q.dataHead > 0 && len(q.data) == cap(q.data) {
		copy(q.data, q.data[q.dataHead:])
		q.data = q.data[:n]
		q.dataHead = 0
	}
	q.data = append(q.data, item)
}

func (q *clientWriteQueue) pushCancelLocked(item writeItem) bool {
	n := len(q.cancels) - q.cancelHead
	if n >= q.cancelCap {
		return false
	}
	if q.cancelHead > 0 && len(q.cancels) == cap(q.cancels) {
		copy(q.cancels, q.cancels[q.cancelHead:])
		q.cancels = q.cancels[:n]
		q.cancelHead = 0
	}
	q.cancels = append(q.cancels, item)
	return true
}

// enqueue appends a data frame or chunk for item.reqID, blocking while the data
// queue is at capacity. Ownership of item.bp transfers to enqueue; on error,
// enqueue recycles item.bp.
func (q *clientWriteQueue) enqueue(
	ctx context.Context,
	closed <-chan struct{},
	item writeItem,
	streamErrFn func() error,
) (bool, error) {
	for {
		q.mu.Lock()
		if q.closed {
			q.mu.Unlock()
			putFrameBuf(item.bp, item.poolClass)
			return false, streamErrFn()
		}
		if item.isChunk && q.canceled[item.reqID] {
			q.mu.Unlock()
			putFrameBuf(item.bp, item.poolClass)
			if err := ctx.Err(); err != nil {
				return false, err
			}
			return false, context.Canceled
		}
		if len(q.data)-q.dataHead < q.dataCap {
			q.pushDataLocked(item)
			q.mu.Unlock()
			q.signalWake()
			return true, nil
		}
		if q.spaceCh == nil {
			q.spaceCh = make(chan struct{})
		}
		waitCh := q.spaceCh
		q.mu.Unlock()

		select {
		case <-waitCh:
		case <-closed:
			putFrameBuf(item.bp, item.poolClass)
			return false, streamErrFn()
		case <-ctx.Done():
			putFrameBuf(item.bp, item.poolClass)
			return false, ctx.Err()
		}
	}
}

// popBatch removes up to maxItems frames (bounded by maxBytes once at least one
// data frame has been popped) in a single lock acquisition. If any priority
// cancel frames are queued, it pops only cancels so they flush ahead of queued
// data frames. Large unchunked frames (> maxBytes) and chunked frames pop one
// at a time so Case 1 drops and priority cancel preemption stay immediate, while
// small control frames drain up to maxItems under one lock.
func (q *clientWriteQueue) popBatch(dst []writeItem, maxItems int, maxBytes int) []writeItem {
	q.mu.Lock()
	defer q.mu.Unlock()
	if q.closed || maxItems <= 0 {
		return dst
	}
	if q.cancelHead < len(q.cancels) {
		for len(dst) < maxItems && q.cancelHead < len(q.cancels) {
			item := q.cancels[q.cancelHead]
			q.cancels[q.cancelHead] = writeItem{}
			q.cancelHead++
			dst = append(dst, item)
		}
		if q.cancelHead == len(q.cancels) {
			if cap(q.cancels) > 256 {
				q.cancels = nil
			} else {
				q.cancels = q.cancels[:0]
			}
			q.cancelHead = 0
		}
		return dst
	}
	poppedData := 0
	poppedBytes := 0
	for len(dst) < maxItems && q.dataHead < len(q.data) {
		item := q.data[q.dataHead]
		if poppedData > 0 && (item.isChunk || (maxBytes > 0 && poppedBytes+item.n > maxBytes)) {
			break
		}
		q.data[q.dataHead] = writeItem{}
		q.dataHead++
		if item.isChunk {
			if item.isFinal {
				q.reqState[item.reqID] = reqStateWireDone
			} else {
				q.reqState[item.reqID] = reqStateWireStarted
			}
		}
		dst = append(dst, item)
		poppedData++
		poppedBytes += item.n
		if item.isChunk || (maxBytes > 0 && poppedBytes >= maxBytes) {
			break
		}
	}
	if poppedData > 0 {
		if q.dataHead == len(q.data) {
			if cap(q.data) > 512 {
				q.data = nil
			} else {
				q.data = q.data[:0]
			}
			q.dataHead = 0
		}
		q.signalSpaceLocked()
	}
	return dst
}

// cancelRequest atomically drops all unsent queued frames belonging to reqID
// and decides whether a cancel frame must be emitted on the wire:
//   - Case 1 (wire not started): all frames dropped silently; no cancel sent.
//   - Case 2 (mid-chunk): remaining chunks dropped; chunk-cancel queued.
//   - Case 3 (all frames already popped): non-chunk flagCancel queued.
func (q *clientWriteQueue) cancelRequest(
	reqID uint64,
	msgID uint8,
	baseFlags uint8,
	isChunked bool,
	failFn func(error),
) bool {
	q.mu.Lock()
	if q.closed {
		q.mu.Unlock()
		return false
	}
	if isChunked {
		q.canceled[reqID] = true
	}

	// Remove all unsent frames of reqID while preserving FIFO order of all
	// other requests.
	removed := 0
	if q.dataHead < len(q.data) {
		writeIdx := 0
		for i := q.dataHead; i < len(q.data); i++ {
			it := q.data[i]
			if it.reqID == reqID {
				putFrameBuf(it.bp, it.poolClass)
				removed++
				continue
			}
			q.data[writeIdx] = it
			writeIdx++
		}
		for i := writeIdx; i < len(q.data); i++ {
			q.data[i] = writeItem{}
		}
		q.data = q.data[:writeIdx]
		q.dataHead = 0
		if removed > 0 {
			q.signalSpaceLocked()
		}
	}

	var cancelFlags uint8
	if !isChunked {
		if removed > 0 {
			// Case 1: single frame dropped before writeLoop popped it.
			q.mu.Unlock()
			return false
		}
		// Case 3: single frame already popped for wire write.
		cancelFlags = baseFlags | flagCancel
	} else {
		state := q.reqState[reqID]
		delete(q.reqState, reqID)

		switch state {
		case reqStateNone:
			// Case 1: canceled before first chunk hit the wire.
			q.mu.Unlock()
			return false
		case reqStateWireStarted:
			// Case 2: canceled midway through a chunked request.
			cancelFlags = baseFlags | flagChunk | flagFinalChunk | flagCancel
		case reqStateWireDone:
			// Case 3: all chunks were already popped for wire write.
			cancelFlags = baseFlags | flagCancel
		}
	}

	bp, class := getFrameBuf(frameHeaderSize)
	b := (*bp)[:frameHeaderSize]
	encodeFrameHeader(b, 0, msgID, reqID, cancelFlags)
	cancelItem := writeItem{
		bp:        bp,
		n:         frameHeaderSize,
		poolClass: class,
		reqID:     reqID,
		isCancel:  true,
	}
	if !q.pushCancelLocked(cancelItem) {
		q.mu.Unlock()
		putFrameBuf(bp, class)
		if failFn != nil {
			failFn(ErrStreamBroken)
		}
		return false
	}
	q.mu.Unlock()
	q.signalWake()
	return true
}

// enqueueDirectCancel enqueues a cancel frame directly into the priority cancel
// queue (used for explicit chunk-cancel injection in tests).
func (q *clientWriteQueue) enqueueDirectCancel(msgID uint8, reqID uint64, flags uint8, failFn func(error)) bool {
	q.mu.Lock()
	if q.closed {
		q.mu.Unlock()
		return false
	}
	bp, class := getFrameBuf(frameHeaderSize)
	b := (*bp)[:frameHeaderSize]
	encodeFrameHeader(b, 0, msgID, reqID, flags)
	cancelItem := writeItem{
		bp:        bp,
		n:         frameHeaderSize,
		poolClass: class,
		reqID:     reqID,
		isCancel:  true,
	}
	if !q.pushCancelLocked(cancelItem) {
		q.mu.Unlock()
		putFrameBuf(bp, class)
		if failFn != nil {
			failFn(ErrStreamBroken)
		}
		return false
	}
	q.mu.Unlock()
	q.signalWake()
	return true
}

func (q *clientWriteQueue) finishReq(reqID uint64) {
	q.mu.Lock()
	delete(q.reqState, reqID)
	delete(q.canceled, reqID)
	q.mu.Unlock()
}

func (q *clientWriteQueue) close() {
	q.mu.Lock()
	if q.closed {
		q.mu.Unlock()
		return
	}
	q.closed = true
	for i := q.dataHead; i < len(q.data); i++ {
		putFrameBuf(q.data[i].bp, q.data[i].poolClass)
	}
	for i := q.cancelHead; i < len(q.cancels); i++ {
		putFrameBuf(q.cancels[i].bp, q.cancels[i].poolClass)
	}
	q.data = nil
	q.dataHead = 0
	q.cancels = nil
	q.cancelHead = 0
	q.reqState = nil
	q.canceled = nil
	q.signalSpaceLocked()
	q.mu.Unlock()
}

// nodeBulkRecvBudget bounds total in-flight bulk receive payload bytes across
// all server streams and peers on a Transport, reserving 50% strictly for
// priority replication/catchup/coordinator traffic so saturated client bulk
// writes waiting on quorum acks cannot mutually deadlock the cluster.
type nodeBulkRecvBudget struct {
	mu           sync.Mutex
	limit        int64
	used         int64
	nonPrioLimit int64
	nonPrioUsed  int64
}

func newNodeBulkRecvBudget(limit int64) *nodeBulkRecvBudget {
	if limit <= 0 {
		return nil
	}
	return &nodeBulkRecvBudget{
		limit:        limit,
		nonPrioLimit: limit / 2,
	}
}

func isPriorityBulkRecv(msgID uint8) bool {
	return isPriorityBulkMsg(msgID) || isCoordinatorMsg(msgID)
}

func (b *nodeBulkRecvBudget) tryReserve(n int64, isPriority bool) bool {
	if b == nil || n <= 0 {
		return true
	}
	b.mu.Lock()
	defer b.mu.Unlock()
	if isPriority {
		if b.used > 0 && b.used+n > b.limit {
			return false
		}
		b.used += n
		return true
	}
	if b.nonPrioUsed+n > b.nonPrioLimit || b.used+n > b.limit {
		return false
	}
	b.nonPrioUsed += n
	b.used += n
	return true
}

func (b *nodeBulkRecvBudget) release(n int64, isPriority bool) {
	if b == nil || n <= 0 {
		return
	}
	b.mu.Lock()
	b.used -= n
	if !isPriority {
		b.nonPrioUsed -= n
	}
	b.mu.Unlock()
}

func (b *nodeBulkRecvBudget) usedBytes() int64 {
	if b == nil {
		return 0
	}
	b.mu.Lock()
	u := b.used
	b.mu.Unlock()
	return u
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
	charged   int
	offset    int
	buf       []byte
	bp        *[]byte
	poolClass int
}

// streamBase contains framing, coalesced write buffering, and multi-chunk
// reassembly shared by client and server streams.
type streamBase struct {
	conn           net.Conn
	br             *bufio.Reader
	bw             *bufio.Writer
	lane           uint8
	handshake      HandshakeInfo
	logr           logger.Logger
	maxPayload     int
	chunkThreshold int
	chunkSize      int
	readTimeout    time.Duration
	writeTimeout   time.Duration
	writeCh        chan writeItem
	overload       *overloadQueue
	bulkRecvBudget *nodeBulkRecvBudget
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
	handshake HandshakeInfo,
	cfg Config,
	stats *transportStats,
	allocWriteCh bool,
) streamBase {
	bufSize := controlBufSize
	writeCap := controlWriteQueueCap
	maxPayload := cfg.MaxSmallFrameBytes
	if lane == laneBulk {
		bufSize = bulkBufSize
		writeCap = bulkWriteQueueCap
		maxPayload = cfg.MaxBulkFrameBytes
	}
	var writeCh chan writeItem
	if allocWriteCh {
		writeCh = make(chan writeItem, writeCap)
	}
	return streamBase{
		conn:           conn,
		br:             bufio.NewReaderSize(conn, bufSize),
		bw:             bufio.NewWriterSize(conn, bufSize),
		lane:           lane,
		handshake:      handshake,
		logr:           cfg.Logger,
		maxPayload:     maxPayload,
		chunkThreshold: cfg.BulkChunkThreshold,
		chunkSize:      cfg.BulkChunkSize,
		readTimeout:    cfg.ReadTimeout,
		writeTimeout:   cfg.WriteTimeout,
		writeCh:        writeCh,
		closed:         make(chan struct{}),
		stats:          stats,
		counter:        stats.counter(),
	}
}

func (s *streamBase) warnLog(msg string, args ...any) {
	if s.logr != nil {
		s.logr.Warn(msg, args...)
		return
	}
	slog.Default().Warn(msg, args...)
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
				refreshDeadline()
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

type rejectedChunk struct {
	rem    int
	reason int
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
	rejectedChunks map[uint64]rejectedChunk,
	expectResponse bool,
	canAccept func(msgID uint8, incomingBytes int) bool,
	onReject func(msgID uint8, reqID uint64, reason int),
) (msgID uint8, reqID uint64, flags uint8, payload []byte, bufPtr *[]byte, poolClass int, recvCharged int, err error) {
	maxReassembly := max(4*s.maxPayload, 160<<20)

	for {
		if err = s.readHeader(len(reassembly) > 0 || len(rejectedChunks) > 0); err != nil {
			return 0, 0, 0, nil, nil, -1, 0, err
		}

		frameLen := binary.BigEndian.Uint32(s.readHdr[0:4])
		if frameLen < frameMetaSize {
			return 0, 0, 0, nil, nil, -1, 0, broken(errors.New("tcp: frame shorter than header metadata"))
		}
		rawBodyLen := uint64(frameLen) - frameMetaSize
		if rawBodyLen > uint64(s.maxPayload) {
			return 0, 0, 0, nil, nil, -1, 0, ErrFrameTooLarge
		}
		bodyLen := int(rawBodyLen)
		msgID = s.readHdr[4]
		reqID = binary.BigEndian.Uint64(s.readHdr[5:13])
		flags = s.readHdr[13]

		isResp := flags&flagResponse != 0
		if isResp != expectResponse {
			return 0, 0, 0, nil, nil, -1, 0, broken(errors.New("tcp: unexpected frame direction flag"))
		}

		if flags&flagChunk == 0 {
			if flags&flagCancel != 0 {
				if bodyLen > 0 || expectResponse {
					return 0, 0, 0, nil, nil, -1, 0, broken(errors.New("tcp: cancel frame must be empty request"))
				}
				s.counter.received.Add(int64(frameLenSize + frameLen))
				s.stats.cancelFramesRecv.Add(1)
				return msgID, reqID, flags, nil, nil, -1, 0, nil
			}
			if canAccept != nil && !canAccept(msgID, bodyLen) {
				if bodyLen > 0 {
					if err = s.discardBody(bodyLen); err != nil {
						return 0, 0, 0, nil, nil, -1, 0, err
					}
				}
				s.counter.received.Add(int64(frameLenSize + frameLen))
				if onReject != nil {
					onReject(msgID, reqID, OverloadReasonPendingBudget)
				}
				select {
				case <-s.closed:
					return 0, 0, 0, nil, nil, -1, 0, ErrStreamBroken
				default:
				}
				continue
			}
			charged := 0
			prio := isPriorityBulkRecv(msgID)
			if bodyLen > 0 && s.bulkRecvBudget != nil {
				if !s.bulkRecvBudget.tryReserve(int64(bodyLen), prio) {
					if err = s.discardBody(bodyLen); err != nil {
						return 0, 0, 0, nil, nil, -1, 0, err
					}
					s.counter.received.Add(int64(frameLenSize + frameLen))
					if onReject != nil {
						onReject(msgID, reqID, OverloadReasonBulkRecvBudget)
					}
					select {
					case <-s.closed:
						return 0, 0, 0, nil, nil, -1, 0, ErrStreamBroken
					default:
					}
					continue
				}
				charged = bodyLen
			}
			var (
				body []byte
				bp   *[]byte
				cls  = -1
			)
			if bodyLen > 0 {
				// Pool all inbound server request frames (!expectResponse) since
				// serverStream.handleRequest deterministically releases (bp, cls)
				// after the handler and response copy finish. Client responses
				// <= MaxSmallFrameBytes stay heap-allocated because Call() hands
				// payload directly to callers without a release callback.
				if !expectResponse || (s.lane == laneBulk && bodyLen > MaxSmallFrameBytes) {
					bp, cls = getBulkRecvBuf(bodyLen)
					body = (*bp)[:bodyLen:bodyLen]
				} else {
					body = make([]byte, bodyLen)
				}
				if err = s.readBody(body); err != nil {
					putBulkRecvBuf(bp, cls)
					s.bulkRecvBudget.release(int64(charged), prio)
					return 0, 0, 0, nil, nil, -1, 0, err
				}
			}
			s.counter.received.Add(int64(frameLenSize + frameLen))
			return msgID, reqID, flags, body, bp, cls, charged, nil
		}

		// Multi-chunk transfers are only allowed on bulk streams so control
		// streams cannot accumulate partial reassembly buffers.
		if s.lane == laneControl {
			return 0, 0, 0, nil, nil, -1, 0, ErrFrameTooLarge
		}

		s.stats.chunksRecv.Add(1)

		if flags&flagCancel != 0 {
			if bodyLen > 0 {
				return 0, 0, 0, nil, nil, -1, 0, broken(errors.New("tcp: cancel frame must be empty"))
			}
			s.counter.received.Add(int64(frameLenSize + frameLen))
			s.stats.cancelFramesRecv.Add(1)
			if entry, ok := reassembly[reqID]; ok {
				*reassemblyBytes -= entry.totalSize
				s.bulkRecvBudget.release(int64(entry.charged), isPriorityBulkRecv(entry.msgID))
				putBulkRecvBuf(entry.bp, entry.poolClass)
				delete(reassembly, reqID)
			}
			delete(rejectedChunks, reqID)
			continue
		}

		if rc, rejected := rejectedChunks[reqID]; rejected {
			if bodyLen == 0 && flags&flagFinalChunk == 0 {
				return 0, 0, 0, nil, nil, -1, 0, broken(errors.New("tcp: empty non-final chunk frame"))
			}
			if bodyLen > rc.rem {
				return 0, 0, 0, nil, nil, -1, 0, ErrFrameTooLarge
			}
			if bodyLen > 0 {
				if err = s.discardBody(bodyLen); err != nil {
					return 0, 0, 0, nil, nil, -1, 0, err
				}
			}
			s.counter.received.Add(int64(frameLenSize + frameLen))
			if flags&flagFinalChunk != 0 {
				delete(rejectedChunks, reqID)
				if onReject != nil {
					onReject(msgID, reqID, rc.reason)
				}
				select {
				case <-s.closed:
					return 0, 0, 0, nil, nil, -1, 0, ErrStreamBroken
				default:
				}
			} else {
				rc.rem -= bodyLen
				rejectedChunks[reqID] = rc
			}
			continue
		}

		entry, exists := reassembly[reqID]
		if !exists {
			if bodyLen < chunkHintSize {
				return 0, 0, 0, nil, nil, -1, 0, broken(errors.New("tcp: first chunk missing total-size hint"))
			}
			if err = s.readBody(s.readHint[:]); err != nil {
				return 0, 0, 0, nil, nil, -1, 0, err
			}
			rawTotal := uint64(binary.BigEndian.Uint32(s.readHint[:]))
			firstDataLen := bodyLen - chunkHintSize
			if rawTotal == 0 {
				return 0, 0, 0, nil, nil, -1, 0, broken(errors.New("tcp: chunk total-size hint must be positive"))
			}
			if rawTotal > uint64(s.maxPayload) || rawTotal < uint64(firstDataLen) {
				return 0, 0, 0, nil, nil, -1, 0, ErrFrameTooLarge
			}
			if firstDataLen == 0 && flags&flagFinalChunk == 0 {
				return 0, 0, 0, nil, nil, -1, 0, broken(errors.New("tcp: empty non-final chunk frame"))
			}

			if flags&flagFinalChunk != 0 {
				if canAccept != nil && !canAccept(msgID, firstDataLen) {
					if firstDataLen > 0 {
						if err = s.discardBody(firstDataLen); err != nil {
							return 0, 0, 0, nil, nil, -1, 0, err
						}
					}
					s.counter.received.Add(int64(frameLenSize + frameLen))
					if onReject != nil {
						onReject(msgID, reqID, OverloadReasonPendingBudget)
					}
					select {
					case <-s.closed:
						return 0, 0, 0, nil, nil, -1, 0, ErrStreamBroken
					default:
					}
					continue
				}
				charged := 0
				prio := isPriorityBulkRecv(msgID)
				if firstDataLen > 0 && s.bulkRecvBudget != nil {
					if !s.bulkRecvBudget.tryReserve(int64(firstDataLen), prio) {
						if err = s.discardBody(firstDataLen); err != nil {
							return 0, 0, 0, nil, nil, -1, 0, err
						}
						s.counter.received.Add(int64(frameLenSize + frameLen))
						if onReject != nil {
							onReject(msgID, reqID, OverloadReasonBulkRecvBudget)
						}
						select {
						case <-s.closed:
							return 0, 0, 0, nil, nil, -1, 0, ErrStreamBroken
						default:
						}
						continue
					}
					charged = firstDataLen
				}
				var (
					buf []byte
					bp  *[]byte
					cls = -1
				)
				if firstDataLen > 0 {
					if !expectResponse || firstDataLen > MaxSmallFrameBytes {
						bp, cls = getBulkRecvBuf(firstDataLen)
						buf = (*bp)[:firstDataLen:firstDataLen]
					} else {
						buf = make([]byte, firstDataLen)
					}
					if err = s.readBody(buf); err != nil {
						putBulkRecvBuf(bp, cls)
						s.bulkRecvBudget.release(int64(charged), prio)
						return 0, 0, 0, nil, nil, -1, 0, err
					}
				}
				s.counter.received.Add(int64(frameLenSize + frameLen))
				return msgID, reqID, flags, buf, bp, cls, charged, nil
			}

			totalSize := int(rawTotal)
			if canAccept != nil && !canAccept(msgID, totalSize) {
				if len(rejectedChunks) >= maxRejectedChunks {
					return 0, 0, 0, nil, nil, -1, 0, ErrFrameTooLarge
				}
				if firstDataLen > 0 {
					if err = s.discardBody(firstDataLen); err != nil {
						return 0, 0, 0, nil, nil, -1, 0, err
					}
				}
				s.counter.received.Add(int64(frameLenSize + frameLen))
				rejectedChunks[reqID] = rejectedChunk{rem: totalSize - firstDataLen, reason: OverloadReasonPendingBudget}
				continue
			}

			if len(reassembly) >= maxActiveReassemblies {
				return 0, 0, 0, nil, nil, -1, 0, ErrFrameTooLarge
			}
			if *reassemblyBytes+totalSize > maxReassembly {
				return 0, 0, 0, nil, nil, -1, 0, ErrFrameTooLarge
			}

			charged := 0
			prio := isPriorityBulkRecv(msgID)
			if s.bulkRecvBudget != nil {
				if !s.bulkRecvBudget.tryReserve(int64(totalSize), prio) {
					if len(rejectedChunks) >= maxRejectedChunks {
						return 0, 0, 0, nil, nil, -1, 0, ErrFrameTooLarge
					}
					if firstDataLen > 0 {
						if err = s.discardBody(firstDataLen); err != nil {
							return 0, 0, 0, nil, nil, -1, 0, err
						}
					}
					s.counter.received.Add(int64(frameLenSize + frameLen))
					rejectedChunks[reqID] = rejectedChunk{rem: totalSize - firstDataLen, reason: OverloadReasonBulkRecvBudget}
					continue
				}
				charged = totalSize
			}

			bp, cls := getBulkRecvBuf(totalSize)
			buf := (*bp)[:totalSize:totalSize]
			if firstDataLen > 0 {
				if err = s.readBody(buf[:firstDataLen]); err != nil {
					s.bulkRecvBudget.release(int64(charged), prio)
					putBulkRecvBuf(bp, cls)
					return 0, 0, 0, nil, nil, -1, 0, err
				}
			}
			s.counter.received.Add(int64(frameLenSize + frameLen))

			reassembly[reqID] = &reassemblyEntry{
				msgID:     msgID,
				flags:     flags,
				totalSize: totalSize,
				charged:   charged,
				offset:    firstDataLen,
				buf:       buf,
				bp:        bp,
				poolClass: cls,
			}
			*reassemblyBytes += totalSize
			continue
		}

		if bodyLen == 0 && flags&flagFinalChunk == 0 {
			return 0, 0, 0, nil, nil, -1, 0, broken(errors.New("tcp: empty non-final chunk frame"))
		}
		if entry.offset+bodyLen > entry.totalSize || entry.offset+bodyLen > s.maxPayload {
			return 0, 0, 0, nil, nil, -1, 0, ErrFrameTooLarge
		}
		if bodyLen > 0 {
			if err = s.readBody(entry.buf[entry.offset : entry.offset+bodyLen]); err != nil {
				return 0, 0, 0, nil, nil, -1, 0, err
			}
		}
		entry.offset += bodyLen
		s.counter.received.Add(int64(frameLenSize + frameLen))

		if flags&flagFinalChunk != 0 {
			*reassemblyBytes -= entry.totalSize
			delete(reassembly, reqID)
			return entry.msgID, reqID, entry.flags | (flags & flagError), entry.buf[:entry.offset:entry.offset], entry.bp, entry.poolClass, entry.charged, nil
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

	writeQ    *clientWriteQueue
	nextReqID atomic.Uint64
	failed    atomic.Bool

	pendingMu sync.Mutex
	failedErr error
	pending   map[uint64]*pendingCall
}

func newClientStream(conn net.Conn, lane uint8, handshake HandshakeInfo, cfg Config, stats *transportStats, wg *sync.WaitGroup) *clientStream {
	writeCap := controlWriteQueueCap
	if lane == laneBulk {
		writeCap = bulkWriteQueueCap
	}
	cs := &clientStream{
		streamBase: newStreamBase(conn, lane, handshake, cfg, stats, false),
		writeQ:     newClientWriteQueue(writeCap, maxCancelQueueCap),
		pending:    make(map[uint64]*pendingCall, 32),
	}
	stats.connections.Add(1)
	wg.Add(2)
	go func() {
		defer wg.Done()
		cs.clientWriteLoop()
	}()
	go func() {
		defer wg.Done()
		cs.readLoop()
	}()
	return cs
}

func (cs *clientStream) clientWriteLoop() {
	var lastDeadline time.Time
	refreshEvery := cs.writeTimeout / 4
	refreshDeadline := func() {
		if cs.writeTimeout > 0 {
			now := time.Now()
			if lastDeadline.IsZero() || now.Sub(lastDeadline) >= refreshEvery {
				_ = cs.conn.SetWriteDeadline(now.Add(cs.writeTimeout))
				lastDeadline = now
			}
		}
	}

	wakeCh := cs.writeQ.wakeCh()
	var batchBuf [64]writeItem
	for {
		batch := cs.writeQ.popBatch(batchBuf[:0], len(batchBuf), MaxSmallFrameBytes)
		if len(batch) == 0 {
			select {
			case <-cs.closed:
				return
			case <-wakeCh:
				continue
			}
		}

		for i := range batch {
			refreshDeadline()
			if err := cs.writeOne(batch[i]); err != nil {
				for j := i + 1; j < len(batch); j++ {
					putFrameBuf(batch[j].bp, batch[j].poolClass)
				}
				cs.fail(broken(err))
				return
			}
			batch[i] = writeItem{}
		}

		if err := cs.bw.Flush(); err != nil {
			cs.fail(broken(err))
			return
		}
	}
}

func (cs *clientStream) enqueueClientMessage(
	ctx context.Context,
	msgID uint8,
	reqID uint64,
	baseFlags uint8,
	payload []byte,
) (bool, error) {
	if cs.lane == laneControl || len(payload) <= cs.chunkThreshold {
		select {
		case <-cs.closed:
			return false, cs.err()
		case <-ctx.Done():
			return false, ctx.Err()
		default:
		}

		total := frameHeaderSize + len(payload)
		bp, class := getFrameBuf(total)
		b := (*bp)[:total]
		encodeFrameHeader(b, len(payload), msgID, reqID, baseFlags)
		copy(b[frameHeaderSize:], payload)

		return cs.writeQ.enqueue(ctx, cs.closed, writeItem{
			bp:        bp,
			n:         total,
			poolClass: class,
			reqID:     reqID,
			isChunk:   false,
			isFinal:   true,
		}, cs.err)
	}

	totalPayload := len(payload)
	chunkSize := cs.chunkSize
	sentAny := false

	for offset := 0; offset < totalPayload; {
		select {
		case <-cs.closed:
			return sentAny, cs.err()
		case <-ctx.Done():
			if sentAny {
				if cs.writeQ.cancelRequest(reqID, msgID, baseFlags, true, cs.fail) {
					cs.stats.cancelFramesSent.Add(1)
				}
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

		if _, err := cs.writeQ.enqueue(ctx, cs.closed, writeItem{
			bp:        bp,
			n:         total,
			poolClass: class,
			reqID:     reqID,
			isChunk:   true,
			isFinal:   isFinal,
		}, cs.err); err != nil {
			if sentAny && ctx.Err() != nil {
				if cs.writeQ.cancelRequest(reqID, msgID, baseFlags, true, cs.fail) {
					cs.stats.cancelFramesSent.Add(1)
				}
			}
			return sentAny, err
		}
		sentAny = true
		cs.stats.chunksSent.Add(1)
		offset = end
	}
	return true, nil
}

func (cs *clientStream) enqueueChunkCancel(msgID uint8, reqID uint64, baseFlags uint8, failFn func(error)) {
	if cs.writeQ.enqueueDirectCancel(msgID, reqID, baseFlags|flagChunk|flagFinalChunk|flagCancel, failFn) {
		cs.stats.cancelFramesSent.Add(1)
	}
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
		cs.stats.streamErrors.Add(1)
	}
	cs.stats.connections.Add(-1)
	close(cs.closed)
	cs.writeQ.close()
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
		msgID, reqID, flags, payload, bp, poolClass, _, err := cs.readNextMessage(reassembly, &reassemblyBytes, nil, true, nil, nil)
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
	// readLoop already delivered into w.ch with pendingMu locked; recycle
	// any pooled bulk receive buffer since this caller is abandoning the call.
	select {
	case res := <-w.ch:
		putBulkRecvBuf(res.bp, res.poolClass)
	default:
	}
	return false
}

func (cs *clientStream) call(ctx context.Context, msgID uint8, payload []byte, wantPooled bool, onEnqueued func()) (uint8, []byte, func(), bool, error) {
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

	isChunked := cs.lane != laneControl && len(payload) > cs.chunkThreshold
	if isChunked {
		defer cs.writeQ.finishReq(reqID)
	}

	sentAny, err := cs.enqueueClientMessage(ctx, msgID, reqID, 0, payload)
	if err != nil {
		cs.cancelPending(reqID, w)
		return 0, nil, noopRelease, sentAny, err
	}
	if onEnqueued != nil {
		onEnqueued()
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
				if cs.writeQ.cancelRequest(reqID, msgID, 0, isChunked, cs.fail) {
					cs.stats.cancelFramesSent.Add(1)
				}
			}
			return 0, nil, noopRelease, true, ctx.Err()
		case <-timer.C:
			releaseTimer(timer)
			if cs.cancelPending(reqID, w) {
				if cs.writeQ.cancelRequest(reqID, msgID, 0, isChunked, cs.fail) {
					cs.stats.cancelFramesSent.Add(1)
				}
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
			if cs.writeQ.cancelRequest(reqID, msgID, 0, isChunked, cs.fail) {
				cs.stats.cancelFramesSent.Add(1)
			}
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

// watchPool bounds active and waiting watches across all connections.
// opening another stream does not give a peer more waiting slots.
type watchPool struct {
	slots   chan struct{}
	pending pendingBudget
}

// serverStream handles full-duplex request reading, concurrent handler
// execution, and serialized response writing for an accepted TCP connection.
type serverStream struct {
	streamBase

	handler         Handler
	pooledHandler   PooledHandler
	handlerSem      chan struct{}
	replHandlerSem  chan struct{}
	coordHandlerSem chan struct{}
	watches         *watchPool
	handlers        *handlerPool
	ctx             context.Context
	cancel          context.CancelFunc
	onClose         func(*serverStream)

	inFlightMu sync.Mutex
	inFlight   map[uint64]context.CancelFunc

	normalPending pendingBudget
	replPending   pendingBudget
	coordPending  pendingBudget

	closeOnce  sync.Once
	handlersWG sync.WaitGroup
}

func newServerStream(
	conn net.Conn,
	lane uint8,
	handshake HandshakeInfo,
	cfg Config,
	stats *transportStats,
	handler Handler,
	handlerSem chan struct{},
	replHandlerSem chan struct{},
	coordHandlerSem chan struct{},
	watches *watchPool,
	handlers *handlerPool,
	bulkRecvBudget *nodeBulkRecvBudget,
	onClose func(*serverStream),
	wg *sync.WaitGroup,
) *serverStream {
	return newServerStreamWithPooled(
		conn, lane, handshake, cfg, stats, handler, nil,
		handlerSem, replHandlerSem, coordHandlerSem, watches, handlers, bulkRecvBudget, onClose, wg,
	)
}

func newServerStreamWithPooled(
	conn net.Conn,
	lane uint8,
	handshake HandshakeInfo,
	cfg Config,
	stats *transportStats,
	handler Handler,
	pooledHandler PooledHandler,
	handlerSem chan struct{},
	replHandlerSem chan struct{},
	coordHandlerSem chan struct{},
	watches *watchPool,
	handlers *handlerPool,
	bulkRecvBudget *nodeBulkRecvBudget,
	onClose func(*serverStream),
	wg *sync.WaitGroup,
) *serverStream {
	maxPendingCount := max(256, cap(handlerSem))
	maxPendingBytes := max(4<<20, 16*cfg.MaxSmallFrameBytes)
	replMaxPendingBytes := maxPendingBytes
	if lane == laneBulk {
		// Keep normalPending at 10 MiB for client overload isolation while
		// giving replication streams a dedicated 40 MiB pending budget for
		// pipelined bulk replication batches.
		maxPendingBytes = max(8<<20, cfg.MaxBulkFrameBytes/4)
		replMaxPendingBytes = max(32<<20, cfg.MaxBulkFrameBytes)
	}
	replMaxPendingCount := maxPendingCount
	if replHandlerSem != nil {
		replMaxPendingCount = max(256, cap(replHandlerSem))
	}
	coordMaxPendingCount := maxPendingCount
	if coordHandlerSem != nil {
		coordMaxPendingCount = max(256, cap(coordHandlerSem))
	}
	coordMaxPendingBytes := max(4<<20, 16*cfg.MaxSmallFrameBytes)

	base := newStreamBase(conn, lane, handshake, cfg, stats, true)
	base.overload = newOverloadQueue(maxOverloadQueue)
	base.bulkRecvBudget = bulkRecvBudget
	// Use a stream-scoped context rather than the transport's base context so
	// Transport.Close() can close the socket before canceling in-flight handlers.
	// Attach stream metadata once per stream to avoid per-request allocations.
	streamCtx := withPeerHandshake(withMaxResponseBytes(context.Background(), base.maxPayload), handshake)
	ctx, cancel := context.WithCancel(streamCtx)
	ss := &serverStream{
		streamBase:      base,
		handler:         handler,
		pooledHandler:   pooledHandler,
		handlerSem:      handlerSem,
		replHandlerSem:  replHandlerSem,
		coordHandlerSem: coordHandlerSem,
		watches:         watches,
		handlers:        handlers,
		ctx:             ctx,
		cancel:          cancel,
		onClose:         onClose,
		inFlight:        make(map[uint64]context.CancelFunc, 16),
		normalPending: pendingBudget{
			maxCount: maxPendingCount,
			maxBytes: maxPendingBytes,
		},
		replPending: pendingBudget{
			maxCount: replMaxPendingCount,
			maxBytes: replMaxPendingBytes,
		},
		coordPending: pendingBudget{
			maxCount: coordMaxPendingCount,
			maxBytes: coordMaxPendingBytes,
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
			ss.stats.streamErrors.Add(1)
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
	if msgID == msgIDWatchTableReq && ss.watches != nil {
		return ss.watches.slots, &ss.watches.pending
	}
	if ss.coordHandlerSem != nil && isCoordinatorMsg(msgID) {
		return ss.coordHandlerSem, &ss.coordPending
	}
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

func (ss *serverStream) releaseBulkRecv(msgID uint8, charged int, bp *[]byte, poolClass int) {
	putBulkRecvBuf(bp, poolClass)
	if charged > 0 && ss.bulkRecvBudget != nil {
		ss.bulkRecvBudget.release(int64(charged), isPriorityBulkRecv(msgID))
	}
}

func (ss *serverStream) canAcceptRequest(msgID uint8, incomingBytes int) bool {
	sem, budget := ss.selectHandlerPool(msgID)
	if len(sem) < cap(sem) {
		return true
	}
	return budget.hasCapacity(incomingBytes)
}

func (ss *serverStream) overloadLane(msgID uint8) int {
	if msgID == msgIDWatchTableReq && ss.watches != nil {
		return OverloadLaneWatch
	}
	if ss.coordHandlerSem != nil && isCoordinatorMsg(msgID) {
		return OverloadLaneCoord
	}
	if ss.replHandlerSem != nil {
		if ss.lane == laneControl {
			if isPriorityControlMsg(msgID) {
				return OverloadLaneRepl
			}
		} else if isPriorityBulkMsg(msgID) {
			return OverloadLaneRepl
		}
	}
	if ss.lane == laneBulk {
		return OverloadLaneBulk
	}
	return OverloadLaneControl
}

func (ss *serverStream) enqueueOverloaded(msgID uint8, reqID uint64, reason int) {
	select {
	case <-ss.closed:
		return
	default:
	}
	lane := ss.overloadLane(msgID)
	ss.stats.errors.Add(1)
	ss.stats.overloaded.Add(1)
	if reason >= 0 && reason < OverloadReasonCount {
		ss.stats.overloadedByLaneReason[lane][reason].Add(1)
	}
	switch reason {
	case OverloadReasonBulkRecvBudget:
		ss.stats.bulkRecvRejects.Add(1)
	case OverloadReasonPendingBudget:
		ss.stats.pendingBudgetRejects.Add(1)
	}
	_, saturated := ss.overload.enqueue(overloadResp{msgID: msgID, reqID: reqID}, ss.closed)
	if saturated {
		ss.stats.overloadQueueKills.Add(1)
		ss.stats.overloadedByLaneReason[lane][OverloadReasonQueueSaturated].Add(1)
		if allow, suppressed := ss.stats.overloadKillLog.allow(tcpWarnLogInterval); allow {
			peer := ""
			if ss.conn != nil && ss.conn.RemoteAddr() != nil {
				peer = ss.conn.RemoteAddr().String()
			}
			ss.warnLog(
				"tcp: overload queue saturated; closing stream",
				"lane", OverloadLaneNames[lane],
				"peer", peer,
				"msg_id", msgID,
				"suppressed", suppressed,
			)
		}
		// Peer is not draining overload replies quickly enough to stay within
		// the per-stream cap; fail the stream so waiting callers get a
		// transport error instead of hanging until RPC timeout.
		ss.fail(ErrStreamBroken)
	}
}

// handlerJob is one admitted request passed to handleRequest.
type handlerJob struct {
	ss          *serverStream
	reqCtx      context.Context
	reqCancel   context.CancelFunc
	sem         chan struct{}
	msgID       uint8
	reqID       uint64
	payload     []byte
	bp          *[]byte
	poolClass   int
	recvCharged int
}

func (j handlerJob) run() {
	j.ss.handleRequest(j.reqCtx, j.reqCancel, j.sem, j.msgID, j.reqID, j.payload, j.bp, j.poolClass, j.recvCharged)
}

// handlerPool runs requests on goroutines that stay alive between requests.
// a worker keeps the stack it grew in an earlier request.  a new goroutine
// starts on a small stack and copies it each time the handler chain grows it.
// when no worker is idle the request gets a new goroutine, so handlers that
// block for a long time or wait on other requests never stall dispatch.
type handlerPool struct {
	jobs       chan handlerJob
	stop       chan struct{}
	maxWorkers int32
	workers    atomic.Int32
	wg         sync.WaitGroup
}

func newHandlerPool(maxWorkers int) *handlerPool {
	return &handlerPool{
		jobs:       make(chan handlerJob),
		stop:       make(chan struct{}),
		maxWorkers: int32(maxWorkers),
	}
}

// dispatch never blocks.  it gives job to an idle worker, else starts a new
// worker, else runs job on a goroutine that exits after the request.
func (p *handlerPool) dispatch(job handlerJob) {
	select {
	case p.jobs <- job:
		return
	default:
	}
	if p.workers.Add(1) <= p.maxWorkers {
		p.wg.Add(1)
		go p.worker(job)
		return
	}
	p.workers.Add(-1)
	go job.run()
}

func (p *handlerPool) worker(job handlerJob) {
	defer func() {
		p.workers.Add(-1)
		p.wg.Done()
	}()
	for {
		job.run()
		// an idle worker must not keep the last request's payload or stream alive.
		job = handlerJob{}
		select {
		case job = <-p.jobs:
		case <-p.stop:
			return
		}
	}
}

// close stops idle workers and waits for all workers to exit.  the caller
// must make sure no dispatch happens after close starts.
func (p *handlerPool) close() {
	close(p.stop)
	p.wg.Wait()
}

func (ss *serverStream) startHandler(sem chan struct{}, msgID uint8, reqID uint64, payload []byte, bp *[]byte, poolClass int, recvCharged int) {
	reqCtx, reqCancel := context.WithCancel(ss.ctx)
	ss.registerInFlight(reqID, reqCancel)
	ss.handlersWG.Add(1)
	if ss.handlers == nil {
		go ss.handleRequest(reqCtx, reqCancel, sem, msgID, reqID, payload, bp, poolClass, recvCharged)
		return
	}
	ss.handlers.dispatch(handlerJob{
		ss:          ss,
		reqCtx:      reqCtx,
		reqCancel:   reqCancel,
		sem:         sem,
		msgID:       msgID,
		reqID:       reqID,
		payload:     payload,
		bp:          bp,
		poolClass:   poolClass,
		recvCharged: recvCharged,
	})
}

func (ss *serverStream) enqueueOrHandle(sem chan struct{}, budget *pendingBudget, msgID uint8, reqID uint64, payload []byte, bp *[]byte, poolClass int, recvCharged int) bool {
	select {
	case <-ss.closed:
		ss.releaseBulkRecv(msgID, recvCharged, bp, poolClass)
		return false
	default:
	}

	select {
	case sem <- struct{}{}:
		ss.startHandler(sem, msgID, reqID, payload, bp, poolClass, recvCharged)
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
		go ss.waitAndHandleRequest(reqCtx, reqCancel, sem, budget, msgID, reqID, payload, bp, poolClass, recvCharged, cost)
		return true
	}

	ss.releaseBulkRecv(msgID, recvCharged, bp, poolClass)
	ss.enqueueOverloaded(msgID, reqID, OverloadReasonPendingBudget)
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
	recvCharged int,
	pendingCost int,
) {
	select {
	case sem <- struct{}{}:
		budget.release(pendingCost)
		ss.handleRequest(reqCtx, reqCancel, sem, msgID, reqID, payload, bp, poolClass, recvCharged)
	case <-reqCtx.Done():
		budget.release(pendingCost)
		ss.finishInFlight(reqID, reqCancel)
		ss.releaseBulkRecv(msgID, recvCharged, bp, poolClass)
		ss.handlersWG.Done()
	}
}

func (ss *serverStream) readLoop() {
	defer ss.handlersWG.Wait()

	reassembly := make(map[uint64]*reassemblyEntry)
	defer func() {
		for _, entry := range reassembly {
			ss.releaseBulkRecv(entry.msgID, entry.charged, entry.bp, entry.poolClass)
		}
	}()
	rejectedChunks := make(map[uint64]rejectedChunk)
	reassemblyBytes := 0
	canAccept := ss.canAcceptRequest
	onReject := ss.enqueueOverloaded
	for {
		msgID, reqID, flags, payload, bp, poolClass, recvCharged, err := ss.readNextMessage(reassembly, &reassemblyBytes, rejectedChunks, false, canAccept, onReject)
		if err != nil {
			ss.fail(err)
			return
		}
		if flags&flagCancel != 0 {
			ss.cancelInFlight(reqID)
			continue
		}

		sem, budget := ss.selectHandlerPool(msgID)
		if !ss.enqueueOrHandle(sem, budget, msgID, reqID, payload, bp, poolClass, recvCharged) {
			return
		}
	}
}

func (ss *serverStream) handleRequest(reqCtx context.Context, reqCancel context.CancelFunc, sem chan struct{}, msgID uint8, reqID uint64, payload []byte, bp *[]byte, poolClass int, recvCharged int) {
	defer func() {
		ss.finishInFlight(reqID, reqCancel)
		ss.releaseBulkRecv(msgID, recvCharged, bp, poolClass)
		<-sem
		ss.handlersWG.Done()
	}()

	if reqCtx.Err() != nil {
		return
	}

	var (
		respMsgID   uint8
		respPayload []byte
		respBP      *[]byte
		respRelease func(*[]byte)
		err         error
	)
	if ss.pooledHandler != nil {
		respMsgID, respPayload, respBP, respRelease, err = ss.pooledHandler(reqCtx, msgID, payload)
		if respBP != nil && respRelease != nil {
			defer respRelease(respBP)
		}
	} else {
		respMsgID, respPayload, err = ss.handler(reqCtx, msgID, payload)
	}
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
