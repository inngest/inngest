// Package tcp sends framed cluster messages over separate control and bulk
// TCP connections.  this lets node reports and other small control requests
// proceed without waiting for a snapshot or large replication batch to finish
// on the same connection.  large bulk messages are sent in chunks to limit
// the memory used by each connection's frame buffers.
package tcp

import (
	"context"
	"crypto/sha256"
	"encoding/binary"
	"errors"
	"fmt"
	"io"
	"net"
	"sync"
	"sync/atomic"
	"time"

	"github.com/inngest/inngest/pkg/clusternet"
)

const (
	// MaxSmallFrameBytes is the maximum payload size on the control lane (256 KiB).
	MaxSmallFrameBytes = 256 << 10

	// MaxBulkFrameBytes is the maximum logical payload size on the bulk lane (40 MiB).
	MaxBulkFrameBytes = 40 << 20

	// BulkChunkThreshold is the payload size above which bulk messages are
	// automatically streamed in chunks to bound per-connection buffer memory (1 MiB).
	BulkChunkThreshold = 1 << 20

	// BulkChunkSize is the maximum payload slice per chunk frame (1 MiB).
	BulkChunkSize = 1 << 20

	// DefaultControlStreamsPerNode is the default number of pooled control
	// streams dialed per remote node.
	DefaultControlStreamsPerNode = 4

	// DefaultBulkStreamsPerNode is the default number of pooled bulk streams
	// dialed per remote node.
	DefaultBulkStreamsPerNode = 8

	// MinProtocolVersion is the lowest TCP stream wire protocol version
	// supported by this build.
	MinProtocolVersion = uint8(1)

	// MaxProtocolVersion is the highest TCP stream wire protocol version
	// supported by this build.
	MaxProtocolVersion = uint8(1)

	// DefaultProtocolVersion is the preferred TCP stream wire protocol version.
	DefaultProtocolVersion = MaxProtocolVersion

	// CapTrailingBytes advertises support for forward-compatible trailing
	// fields in wire messages.
	CapTrailingBytes uint64 = 1 << 0

	// DefaultCapabilities is the default capability bitmask advertised during
	// stream handshakes.
	DefaultCapabilities = CapTrailingBytes
)

const (
	defaultDialTimeout                = 3 * time.Second
	defaultReadTimeout                = 30 * time.Second
	defaultWriteTimeout               = 10 * time.Second
	defaultKeepAlivePeriod            = 15 * time.Second
	defaultAuthTimeout                = 5 * time.Second
	defaultMaxConcurrentHandlers      = 2048
	defaultMaxConcurrentReplHandlers  = 256
	defaultMaxConcurrentCoordHandlers = 128
	defaultMaxConcurrentBulkHandlers  = 256
	defaultMaxNodeBulkRecvBytes       = 256 << 20
	dialFailureCooldown               = 15 * time.Millisecond
	chunkCancelTimeout                = 10 * time.Millisecond
	maxActiveReassemblies             = 64
	maxRejectedChunks                 = 1024

	// Wire frame layout:
	//   [0:4]   uint32 BE frameLen = 10 + len(chunkBody)
	//   [4]     uint8     msgID
	//   [5:13]  uint64 BE reqID
	//   [13]    uint8     flags
	//   [14:]   []byte    chunkBody
	frameLenSize    = 4
	frameMetaSize   = 1 + 8 + 1
	frameHeaderSize = frameLenSize + frameMetaSize
	chunkHintSize   = 4

	flagResponse   uint8 = 1 << 0
	flagError      uint8 = 1 << 1
	flagChunk      uint8 = 1 << 2
	flagFinalChunk uint8 = 1 << 3
	flagCancel     uint8 = 1 << 4

	// Stream handshake header:
	//   [0:6]            magic "SSCTCP"
	//   [6]              minVersion (uint8)
	//   [7]              maxVersion (uint8)
	//   [8]              lane (uint8)
	//   [9:17]           clientCapabilities (uint64 BE)
	//   [17:19]          tokenLen (uint16 BE)
	//   [19:19+tokenLen] auth token bytes
	//
	// Server OK reply:
	//   [0]    handshakeAckOK (1 byte)
	//   [1]    negotiatedVersion (1 byte)
	//   [2:10] negotiatedCapabilities (uint64 BE)
	handshakeMagic       = "SSCTCP"
	handshakePreambleLen = 17
	handshakeHeaderLen   = handshakePreambleLen + 2
	handshakeAckReplyLen = 1 + 1 + 8
	maxAuthTokenLen      = 4096

	laneControl uint8 = 1
	laneBulk    uint8 = 2

	handshakeAckBadProto uint8 = 0x00
	handshakeAckOK       uint8 = 0x01
	handshakeAckAuthFail uint8 = 0x02

	controlBufSize = 64 << 10
	bulkBufSize    = 128 << 10

	controlWriteQueueCap = 256
	bulkWriteQueueCap    = 32
	maxCancelQueueCap    = 1024
	// maxOverloadQueue caps pending ErrOverloaded replies per server stream
	// (16,384 * 16 B = 256 KiB). Exceeding it fails the stream instead of
	// silently dropping replies.
	maxOverloadQueue = 16384

	maxErrorPayloadBytes = 64 << 10
)

var (
	// ErrFrameTooLarge is returned when a payload or incoming frame exceeds the
	// configured limit for its lane.
	ErrFrameTooLarge = errors.New("tcp: frame exceeds maximum allowed size")

	// ErrAuthFailed is returned when the peer rejects or fails the handshake
	// authentication token check.
	ErrAuthFailed = clusternet.ErrAuthFailed

	// ErrClosed is returned when an operation is attempted on a closed transport.
	ErrClosed = errors.New("tcp: transport closed")

	// ErrStreamBroken is returned when an underlying TCP stream fails while
	// requests are in flight.
	ErrStreamBroken = errors.New("tcp: stream broken")

	// ErrBadHandshake is returned when the peer sends an invalid stream handshake.
	ErrBadHandshake = errors.New("tcp: invalid stream handshake")

	// ErrOverloaded is returned when the peer's handler and pending queues are
	// saturated and the request is rejected before execution.
	ErrOverloaded = errors.New("tcp: server overloaded")
)

var errOverloadedBytes = []byte(ErrOverloaded.Error())

type maxResponseBytesKey struct{}

// withMaxResponseBytes attaches the stream's maximum response payload size to
// ctx once when a server stream is created.
func withMaxResponseBytes(ctx context.Context, limit int) context.Context {
	return context.WithValue(ctx, maxResponseBytesKey{}, limit)
}

// MaxResponseBytes returns the maximum response payload size in bytes allowed
// on the active TCP server stream, or 0 if ctx has no configured limit.
// Handlers can check this before allocating or encoding large responses that
// would be rejected with ErrFrameTooLarge on the control lane.
func MaxResponseBytes(ctx context.Context) int {
	if ctx == nil {
		return 0
	}
	v, _ := ctx.Value(maxResponseBytesKey{}).(int)
	if v < 0 {
		return 0
	}
	return v
}

// HandshakeInfo holds the protocol version and capability bitmask negotiated
// during a TCP stream handshake.
type HandshakeInfo struct {
	Version      uint8
	Capabilities uint64
}

type peerHandshakeKey struct{}

// withPeerHandshake attaches the stream's negotiated HandshakeInfo to ctx once
// when a server stream is created.
func withPeerHandshake(ctx context.Context, info HandshakeInfo) context.Context {
	return context.WithValue(ctx, peerHandshakeKey{}, info)
}

// PeerHandshake returns the negotiated protocol version and capabilities for
// the active TCP server stream, if present on ctx.
func PeerHandshake(ctx context.Context) (HandshakeInfo, bool) {
	if ctx == nil {
		return HandshakeInfo{}, false
	}
	info, ok := ctx.Value(peerHandshakeKey{}).(HandshakeInfo)
	return info, ok
}

// RemoteError represents an error returned by the remote Handler.
type RemoteError struct {
	Message string
	cause   error
}

// Error implements error.
func (e *RemoteError) Error() string {
	return e.Message
}

// Unwrap returns any sentinel error associated with the remote error.
func (e *RemoteError) Unwrap() error {
	return e.cause
}

func decodeRemoteError(body []byte) error {
	msg := string(body)
	switch msg {
	case ErrFrameTooLarge.Error():
		return &RemoteError{Message: msg, cause: ErrFrameTooLarge}
	case ErrOverloaded.Error():
		return &RemoteError{Message: msg, cause: ErrOverloaded}
	}
	return &RemoteError{Message: msg}
}

func broken(err error) error {
	if errors.Is(err, ErrFrameTooLarge) || errors.Is(err, ErrClosed) || errors.Is(err, ErrStreamBroken) {
		return err
	}
	return fmt.Errorf("%w: %v", ErrStreamBroken, err)
}

// clientHandshake sends the 17-byte preamble (magic, minVersion, maxVersion,
// lane, capabilities) plus the length-prefixed optional auth token, then reads
// the server ack and negotiated version/capabilities.
func clientHandshake(
	ctx context.Context,
	conn net.Conn,
	lane uint8,
	token string,
	minVersion, maxVersion uint8,
	caps uint64,
	timeout time.Duration,
) (HandshakeInfo, error) {
	if len(token) > maxAuthTokenLen {
		return HandshakeInfo{}, fmt.Errorf("%w: auth token exceeds %d bytes", ErrAuthFailed, maxAuthTokenLen)
	}
	if timeout <= 0 || timeout > defaultAuthTimeout {
		timeout = defaultAuthTimeout
	}
	deadline := time.Now().Add(timeout)
	usedCtxDeadline := false
	if d, ok := ctx.Deadline(); ok && d.Before(deadline) {
		deadline = d
		usedCtxDeadline = true
	}
	mapHandshakeIOErr := func(err error) error {
		if ctx.Err() != nil {
			return ctx.Err()
		}
		if usedCtxDeadline {
			var ne net.Error
			if errors.As(err, &ne) && ne.Timeout() {
				return context.DeadlineExceeded
			}
		}
		return fmt.Errorf("%w: %v", ErrBadHandshake, err)
	}
	var (
		deadlineMu   sync.Mutex
		handshakeEnd bool
	)
	_ = conn.SetDeadline(deadline)
	stopCancel := context.AfterFunc(ctx, func() {
		deadlineMu.Lock()
		if !handshakeEnd {
			_ = conn.SetDeadline(time.Now())
		}
		deadlineMu.Unlock()
	})
	defer func() {
		stopCancel()
		deadlineMu.Lock()
		handshakeEnd = true
		deadlineMu.Unlock()
	}()

	var stackBuf [handshakeHeaderLen + 64]byte
	var buf []byte
	totalLen := handshakeHeaderLen + len(token)
	if totalLen <= len(stackBuf) {
		buf = stackBuf[:totalLen]
	} else {
		buf = make([]byte, totalLen)
	}
	copy(buf[:6], handshakeMagic)
	buf[6] = minVersion
	buf[7] = maxVersion
	buf[8] = lane
	binary.BigEndian.PutUint64(buf[9:17], caps)
	binary.BigEndian.PutUint16(buf[17:19], uint16(len(token)))
	copy(buf[19:], token)

	if _, err := conn.Write(buf); err != nil {
		return HandshakeInfo{}, mapHandshakeIOErr(err)
	}

	var ack [1]byte
	if _, err := io.ReadFull(conn, ack[:]); err != nil {
		return HandshakeInfo{}, mapHandshakeIOErr(err)
	}

	var rest [handshakeAckReplyLen - 1]byte
	if ack[0] == handshakeAckOK {
		if _, err := io.ReadFull(conn, rest[:]); err != nil {
			return HandshakeInfo{}, mapHandshakeIOErr(err)
		}
	}

	// Synchronize with AfterFunc before clearing the deadline so a late context
	// cancellation cannot arm an expired deadline on the live socket.
	stopCancel()
	deadlineMu.Lock()
	handshakeEnd = true
	_ = conn.SetDeadline(time.Time{})
	deadlineMu.Unlock()

	if ctx.Err() != nil {
		return HandshakeInfo{}, ctx.Err()
	}

	switch ack[0] {
	case handshakeAckOK:
		negotiatedVersion := rest[0]
		negotiatedCaps := binary.BigEndian.Uint64(rest[1:9])
		if negotiatedVersion == 0 || negotiatedVersion < minVersion || negotiatedVersion > maxVersion {
			return HandshakeInfo{}, fmt.Errorf("%w: negotiated version %d outside [%d, %d]", ErrBadHandshake, negotiatedVersion, minVersion, maxVersion)
		}
		if negotiatedCaps&^caps != 0 {
			return HandshakeInfo{}, fmt.Errorf("%w: negotiated capabilities %#x exceed client capabilities %#x", ErrBadHandshake, negotiatedCaps, caps)
		}
		return HandshakeInfo{
			Version:      negotiatedVersion,
			Capabilities: negotiatedCaps,
		}, nil
	case handshakeAckAuthFail:
		return HandshakeInfo{}, ErrAuthFailed
	default:
		return HandshakeInfo{}, ErrBadHandshake
	}
}

// serverHandshake reads the client's stream preamble, negotiates protocol
// version and capabilities, and verifies the lane identifier and optional
// shared-secret auth token in constant time.
func serverHandshake(
	conn net.Conn,
	authDigests [][sha256.Size]byte,
	serverMin, serverMax uint8,
	serverCaps uint64,
) (uint8, HandshakeInfo, error) {
	var hdr [handshakeHeaderLen]byte
	if _, err := io.ReadFull(conn, hdr[:]); err != nil {
		return 0, HandshakeInfo{}, fmt.Errorf("%w: %v", ErrBadHandshake, err)
	}
	if string(hdr[:6]) != handshakeMagic {
		_, _ = conn.Write([]byte{handshakeAckBadProto})
		return 0, HandshakeInfo{}, ErrBadHandshake
	}

	clientMin := hdr[6]
	clientMax := hdr[7]
	if clientMin == 0 || clientMin > clientMax || serverMin == 0 || serverMin > serverMax {
		_, _ = conn.Write([]byte{handshakeAckBadProto})
		return 0, HandshakeInfo{}, ErrBadHandshake
	}
	negotiatedVersion := min(serverMax, clientMax)
	if negotiatedVersion < max(serverMin, clientMin) {
		_, _ = conn.Write([]byte{handshakeAckBadProto})
		return 0, HandshakeInfo{}, ErrBadHandshake
	}

	lane := hdr[8]
	if lane != laneControl && lane != laneBulk {
		_, _ = conn.Write([]byte{handshakeAckBadProto})
		return 0, HandshakeInfo{}, fmt.Errorf("%w: unknown lane %d", ErrBadHandshake, lane)
	}

	clientCaps := binary.BigEndian.Uint64(hdr[9:17])

	tokenLen := int(binary.BigEndian.Uint16(hdr[17:19]))
	if tokenLen > maxAuthTokenLen {
		_, _ = conn.Write([]byte{handshakeAckAuthFail})
		return 0, HandshakeInfo{}, ErrAuthFailed
	}

	var tokenBytes []byte
	if tokenLen > 0 {
		tokenBytes = make([]byte, tokenLen)
		if _, err := io.ReadFull(conn, tokenBytes); err != nil {
			return 0, HandshakeInfo{}, fmt.Errorf("%w: %v", ErrBadHandshake, err)
		}
	}

	if len(authDigests) > 0 {
		if tokenLen == 0 || !clusternet.MatchSecretDigest(tokenBytes, authDigests) {
			_, _ = conn.Write([]byte{handshakeAckAuthFail})
			return 0, HandshakeInfo{}, ErrAuthFailed
		}
	} else if tokenLen > 0 {
		// Reject a client sending an auth token when the server has none configured
		// so auth misconfigurations fail fast rather than silently bypassing auth.
		_, _ = conn.Write([]byte{handshakeAckAuthFail})
		return 0, HandshakeInfo{}, ErrAuthFailed
	}

	negotiatedCaps := serverCaps & clientCaps
	var reply [handshakeAckReplyLen]byte
	reply[0] = handshakeAckOK
	reply[1] = negotiatedVersion
	binary.BigEndian.PutUint64(reply[2:10], negotiatedCaps)
	if _, err := conn.Write(reply[:]); err != nil {
		return 0, HandshakeInfo{}, fmt.Errorf("%w: write ack: %v", ErrBadHandshake, err)
	}
	return lane, HandshakeInfo{
		Version:      negotiatedVersion,
		Capabilities: negotiatedCaps,
	}, nil
}

func encodeFrameHeader(dst []byte, bodyLen int, msgID uint8, reqID uint64, flags uint8) {
	binary.BigEndian.PutUint32(dst[0:4], uint32(frameMetaSize+bodyLen))
	dst[4] = msgID
	binary.BigEndian.PutUint64(dst[5:13], reqID)
	dst[13] = flags
}

// isPriorityControlMsg reports whether msgID belongs to the replication/catchup
// (1..31) range so saturated client/admin RPC handlers cannot starve
// latency-sensitive replication traffic.
func isPriorityControlMsg(msgID uint8) bool {
	return msgID >= 1 && msgID <= 31
}

// msgIDWatchTableReq must match cluster.MsgWatchTableReq.  a watch holds
// its slot until the table changes or the timer expires, so it has a
// separate pool from lease renewals and bulk reads.
const msgIDWatchTableReq uint8 = 70

// isCoordinatorMsg reports whether msgID belongs to the short-lived
// coordinator/routing (64..95, excluding long-polling MsgWatchTableReq=70)
// range so replication bursts and long-lived table watches cannot starve
// coordinator/lease RPCs.
func isCoordinatorMsg(msgID uint8) bool {
	return msgID >= 64 && msgID <= 95 && msgID != msgIDWatchTableReq
}

// isPriorityBulkMsg reports whether msgID belongs to the replication/catchup
// (1..31) range so bulk client traffic cannot starve large replication batches
// or catchup chunks.
func isPriorityBulkMsg(msgID uint8) bool {
	return msgID >= 1 && msgID <= 31
}

func tuneTCPConn(conn net.Conn, keepAlivePeriod time.Duration) {
	if tc, ok := conn.(*net.TCPConn); ok {
		_ = tc.SetNoDelay(true)
		_ = tc.SetKeepAlive(true)
		if keepAlivePeriod > 0 {
			_ = tc.SetKeepAlivePeriod(keepAlivePeriod)
		}
	}
}

// Frame buffer size classes for sync.Pool reuse. Buffers larger than
// poolClassChunk are not returned to a pool so occasional large non-chunked
// bulk frames do not pin heap memory.
const (
	poolClassSmall  = 4 << 10
	poolClassMedium = 64 << 10
	poolClassLarge  = MaxSmallFrameBytes + frameHeaderSize + chunkHintSize
	poolClassChunk  = BulkChunkSize + frameHeaderSize + chunkHintSize
)

var framePools = [4]sync.Pool{
	{New: func() any { b := make([]byte, poolClassSmall); return &b }},
	{New: func() any { b := make([]byte, poolClassMedium); return &b }},
	{New: func() any { b := make([]byte, poolClassLarge); return &b }},
	{New: func() any { b := make([]byte, poolClassChunk); return &b }},
}

func getFrameBuf(size int) (*[]byte, int) {
	switch {
	case size <= poolClassSmall:
		return framePools[0].Get().(*[]byte), 0
	case size <= poolClassMedium:
		return framePools[1].Get().(*[]byte), 1
	case size <= poolClassLarge:
		return framePools[2].Get().(*[]byte), 2
	case size <= poolClassChunk:
		return framePools[3].Get().(*[]byte), 3
	default:
		b := make([]byte, size)
		return &b, -1
	}
}

func putFrameBuf(bp *[]byte, class int) {
	if bp == nil || class < 0 || class >= len(framePools) {
		return
	}
	framePools[class].Put(bp)
}

// Receive buffer size classes for sync.Pool reuse. Power-of-two/four buckets
// from 512 B up through MaxSmallFrameBytes (256 KiB) and MaxBulkFrameBytes
// (40 MiB) cover both small control/bulk RPC request frames and chunked bulk
// transfers without allocating a fresh slice per RPC.
var bulkRecvSizes = [14]int{
	512,
	2 << 10,
	8 << 10,
	32 << 10,
	64 << 10,
	MaxSmallFrameBytes,
	512 << 10,
	1 << 20,
	2 << 20,
	4 << 20,
	8 << 20,
	16 << 20,
	32 << 20,
	MaxBulkFrameBytes,
}

var bulkRecvPools = [14]sync.Pool{
	{New: func() any { b := make([]byte, 512); return &b }},
	{New: func() any { b := make([]byte, 2<<10); return &b }},
	{New: func() any { b := make([]byte, 8<<10); return &b }},
	{New: func() any { b := make([]byte, 32<<10); return &b }},
	{New: func() any { b := make([]byte, 64<<10); return &b }},
	{New: func() any { b := make([]byte, MaxSmallFrameBytes); return &b }},
	{New: func() any { b := make([]byte, 512<<10); return &b }},
	{New: func() any { b := make([]byte, 1<<20); return &b }},
	{New: func() any { b := make([]byte, 2<<20); return &b }},
	{New: func() any { b := make([]byte, 4<<20); return &b }},
	{New: func() any { b := make([]byte, 8<<20); return &b }},
	{New: func() any { b := make([]byte, 16<<20); return &b }},
	{New: func() any { b := make([]byte, 32<<20); return &b }},
	{New: func() any { b := make([]byte, MaxBulkFrameBytes); return &b }},
}

func getBulkRecvBuf(size int) (*[]byte, int) {
	for i, capSize := range bulkRecvSizes {
		if size <= capSize {
			return bulkRecvPools[i].Get().(*[]byte), i
		}
	}
	b := make([]byte, size)
	return &b, -1
}

func putBulkRecvBuf(bp *[]byte, class int) {
	if bp == nil || class < 0 || class >= len(bulkRecvPools) {
		return
	}
	bulkRecvPools[class].Put(bp)
}

func noopRelease() {}

func makeBulkRelease(bp *[]byte, class int) func() {
	if bp == nil || class < 0 {
		return noopRelease
	}
	var released atomic.Bool
	return func() {
		if released.CompareAndSwap(false, true) {
			putBulkRecvBuf(bp, class)
		}
	}
}

var timerPool = sync.Pool{}

func acquireTimer(d time.Duration) *time.Timer {
	if v := timerPool.Get(); v != nil {
		t := v.(*time.Timer)
		t.Reset(d)
		return t
	}
	return time.NewTimer(d)
}

func releaseTimer(t *time.Timer) {
	t.Stop()
	timerPool.Put(t)
}
