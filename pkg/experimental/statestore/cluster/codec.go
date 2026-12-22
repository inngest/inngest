package cluster

import (
	"encoding/binary"
	"fmt"
	"math"
	"sync"
	"sync/atomic"

	"github.com/inngest/inngest/pkg/experimental/statestore/partition"
	"github.com/inngest/inngest/pkg/experimental/statestore/shard"
	"github.com/inngest/inngest/pkg/experimental/statestore/wal"
)

// codecTrailingBytesIgnored counts total unread trailing bytes tolerated by
// wire RPC decoders during mixed-version rolling upgrades.
var codecTrailingBytesIgnored atomic.Uint64

// CodecTrailingBytesIgnored returns the cumulative number of unknown trailing
// bytes ignored by wire RPC decoders in checkDone.
func CodecTrailingBytesIgnored() uint64 {
	return codecTrailingBytesIgnored.Load()
}

// Binary encoding helpers for compact, allocation-light wire codecs.

// Tiered encoding buffer pools covering small control frames up through
// coalesced 4 MiB bulk replication batches without pinning buffers > 4 MiB.
var binBufMaxCaps = [7]int{
	512,
	4 << 10,
	16 << 10,
	64 << 10,
	256 << 10,
	1 << 20,
	4 << 20,
}

var binBufPools = [7]sync.Pool{
	{New: func() any { b := make([]byte, 0, 512); return &b }},
	{New: func() any { b := make([]byte, 0, 4<<10); return &b }},
	{New: func() any { b := make([]byte, 0, 16<<10); return &b }},
	{New: func() any { b := make([]byte, 0, 64<<10); return &b }},
	{New: func() any { b := make([]byte, 0, 256<<10); return &b }},
	{New: func() any { b := make([]byte, 0, 1<<20); return &b }},
	{New: func() any { b := make([]byte, 0, 4<<20); return &b }},
}

func binBufClass(size int) int {
	for i, maxCap := range binBufMaxCaps {
		if size <= maxCap {
			return i
		}
	}
	return -1
}

// binBufReleaseClass maps a buffer's capacity to the largest pool tier whose
// guaranteed capacity fits within c (floor lookup), rejecting undersized
// (< binBufMaxCaps[0]) and oversized (> binBufMaxCaps[last]) buffers so an
// intermediate-capacity slice grown by append never poisons a larger tier.
func binBufReleaseClass(c int) int {
	if c < binBufMaxCaps[0] || c > binBufMaxCaps[len(binBufMaxCaps)-1] {
		return -1
	}
	for i := len(binBufMaxCaps) - 1; i >= 0; i-- {
		if c >= binBufMaxCaps[i] {
			return i
		}
	}
	return -1
}

func acquireBinBuf(capHint int) *[]byte {
	if cls := binBufClass(capHint); cls >= 0 {
		bp := binBufPools[cls].Get().(*[]byte)
		if cap(*bp) < binBufMaxCaps[cls] {
			*bp = make([]byte, 0, binBufMaxCaps[cls])
		} else {
			*bp = (*bp)[:0]
		}
		return bp
	}
	b := make([]byte, 0, capHint)
	return &b
}

func releaseBinBuf(bp *[]byte) {
	if bp == nil {
		return
	}
	c := cap(*bp)
	cls := binBufReleaseClass(c)
	if cls < 0 {
		return
	}
	*bp = (*bp)[:0]
	binBufPools[cls].Put(bp)
}

type binWriter struct {
	buf []byte
}

func newBinWriter(capHint int) binWriter {
	return binWriter{buf: make([]byte, 0, capHint)}
}

func newBinWriterInto(dst []byte, capHint int) binWriter {
	if cap(dst) < capHint {
		dst = make([]byte, 0, capHint)
	} else {
		dst = dst[:0]
	}
	return binWriter{buf: dst}
}

func (w *binWriter) putBool(v bool) {
	if v {
		w.buf = append(w.buf, 1)
	} else {
		w.buf = append(w.buf, 0)
	}
}

func (w *binWriter) putUint8(v uint8) {
	w.buf = append(w.buf, v)
}

func (w *binWriter) putUint32(v uint32) {
	w.buf = binary.LittleEndian.AppendUint32(w.buf, v)
}

func (w *binWriter) putInt32(v int32) {
	w.putUint32(uint32(v))
}

func (w *binWriter) putUint64(v uint64) {
	w.buf = binary.LittleEndian.AppendUint64(w.buf, v)
}

func (w *binWriter) putInt64(v int64) {
	w.putUint64(uint64(v))
}

func (w *binWriter) putBytes(b []byte) {
	w.putUint32(uint32(len(b)))
	w.buf = append(w.buf, b...)
}

func (w *binWriter) putString(s string) {
	w.putUint32(uint32(len(s)))
	w.buf = append(w.buf, s...)
}

func (w *binWriter) putWALRecord(r wal.Record) {
	w.putUint8(uint8(r.Type))
	w.putUint32(r.ShardID)
	w.putUint64(r.Term)
	w.putUint64(r.LSN)
	w.putUint64(r.PrefixHash)
	w.putBytes(r.Payload)
}

// Wire evolution rules for cluster RPC codecs:
//   - Never reorder, remove, or resize existing fields in an RPC payload.
//   - Always emit every known field unconditionally in encoders (never
//     conditionally omit trailing zero/false/empty fields); omitting trailing
//     fields breaks forward-compatibility because older peers will misparse
//     future appended bytes as the omitted field instead of skipping them in
//     checkDone().
//   - Append new optional fields or length-prefixed extension blocks at the end
//     of the message.
//   - Wire RPC decoders call checkDone(), which tolerates and skips unknown
//     trailing bytes from newer peers (recording them via
//     CodecTrailingBytesIgnored) so rolling upgrades remain forward-compatible.
//   - Snapshot and on-disk persistence decoders call checkExact(), which
//     rejects any trailing bytes as ErrInvalidMessage to preserve storage
//     integrity.

// putExtension appends a uint32 length-prefixed extension block written by fn.
// Older peers that stop reading before this block skip it cleanly via checkDone;
// peers that read it via readExtension get a bounded sub-reader so further
// fields can be appended inside the block without breaking framing.
func (w *binWriter) putExtension(fn func(*binWriter)) {
	lenOff := len(w.buf)
	w.putUint32(0)
	start := len(w.buf)
	if fn != nil {
		fn(w)
	}
	binary.LittleEndian.PutUint32(w.buf[lenOff:lenOff+4], uint32(len(w.buf)-start))
}

// putExtField appends a single TLV (1-byte tag, uint32 length, value bytes)
// optional extension field. Use inside a putExtension block or at the tail of
// a message when independent optional fields may be added or selectively omitted.
func (w *binWriter) putExtField(tag uint8, val []byte) {
	w.putUint8(tag)
	w.putBytes(val)
}

type binReader struct {
	b   []byte
	off int
}

func newBinReader(b []byte) binReader {
	return binReader{b: b}
}

func (r *binReader) remaining() int {
	return len(r.b) - r.off
}

// checkExact verifies that the entire buffer was consumed with no trailing
// bytes. Use for snapshots and on-disk persistence payloads where unexpected
// trailing bytes indicate corruption rather than a newer wire peer.
func (r *binReader) checkExact() error {
	if r.off != len(r.b) {
		return fmt.Errorf("%w: %d trailing bytes", ErrInvalidMessage, len(r.b)-r.off)
	}
	return nil
}

// checkDone finishes decoding a wire RPC payload. Unknown trailing bytes from
// newer peers are skipped cleanly and counted in CodecTrailingBytesIgnored so
// appending fields to existing RPCs remains forward-compatible across rolling
// upgrades.
func (r *binReader) checkDone() error {
	if rem := len(r.b) - r.off; rem > 0 {
		codecTrailingBytesIgnored.Add(uint64(rem))
		r.off = len(r.b)
	}
	return nil
}

// readExtension reads a length-prefixed extension block written by putExtension.
// If no bytes remain (older sender), it returns (binReader{}, false, nil).
// If a truncated length header or body is present, it returns ErrInvalidMessage.
func (r *binReader) readExtension() (binReader, bool, error) {
	if r.remaining() == 0 {
		return binReader{}, false, nil
	}
	n, err := r.getUint32()
	if err != nil {
		return binReader{}, false, err
	}
	if uint64(n) > uint64(r.remaining()) {
		return binReader{}, false, fmt.Errorf("%w: truncated extension len=%d rem=%d", ErrInvalidMessage, n, r.remaining())
	}
	ext := r.b[r.off : r.off+int(n)]
	r.off += int(n)
	return newBinReader(ext), true, nil
}

// readExtFields reads all remaining TLV extension fields written by putExtField,
// invoking fn for each (tag, val). Each val slice aliases the underlying input
// buffer r.b and must be cloned by fn if retained beyond the callback. Unknown
// tags can be ignored in fn (or fn may be nil to validate and skip all
// remaining TLV entries). Truncated headers or values fail with
// ErrInvalidMessage.
func (r *binReader) readExtFields(fn func(tag uint8, val []byte) error) error {
	for r.remaining() > 0 {
		tag, err := r.getUint8()
		if err != nil {
			return err
		}
		n, err := r.getUint32()
		if err != nil {
			return err
		}
		if uint64(n) > uint64(r.remaining()) {
			return fmt.Errorf("%w: truncated ext field tag=%d len=%d rem=%d", ErrInvalidMessage, tag, n, r.remaining())
		}
		var val []byte
		if n > 0 {
			val = r.b[r.off : r.off+int(n)]
			r.off += int(n)
		}
		if fn != nil {
			if err := fn(tag, val); err != nil {
				return err
			}
		}
	}
	return nil
}

func (r *binReader) getBool() (bool, error) {
	v, err := r.getUint8()
	if err != nil {
		return false, err
	}
	return v != 0, nil
}

func (r *binReader) getUint8() (uint8, error) {
	if r.remaining() < 1 {
		return 0, fmt.Errorf("%w: truncated uint8", ErrInvalidMessage)
	}
	v := r.b[r.off]
	r.off++
	return v, nil
}

func (r *binReader) getUint32() (uint32, error) {
	if r.remaining() < 4 {
		return 0, fmt.Errorf("%w: truncated uint32", ErrInvalidMessage)
	}
	v := binary.LittleEndian.Uint32(r.b[r.off : r.off+4])
	r.off += 4
	return v, nil
}

func (r *binReader) getInt32() (int32, error) {
	v, err := r.getUint32()
	return int32(v), err
}

func (r *binReader) getUint64() (uint64, error) {
	if r.remaining() < 8 {
		return 0, fmt.Errorf("%w: truncated uint64", ErrInvalidMessage)
	}
	v := binary.LittleEndian.Uint64(r.b[r.off : r.off+8])
	r.off += 8
	return v, nil
}

func (r *binReader) getInt64() (int64, error) {
	v, err := r.getUint64()
	return int64(v), err
}

func (r *binReader) getBytes() ([]byte, error) {
	n, err := r.getUint32()
	if err != nil {
		return nil, err
	}
	if uint64(n) > uint64(r.remaining()) {
		return nil, fmt.Errorf("%w: truncated byte slice len=%d rem=%d", ErrInvalidMessage, n, r.remaining())
	}
	if n == 0 {
		return nil, nil
	}
	out := make([]byte, n)
	copy(out, r.b[r.off:r.off+int(n)])
	r.off += int(n)
	return out, nil
}

func (r *binReader) getString() (string, error) {
	n, err := r.getUint32()
	if err != nil {
		return "", err
	}
	if uint64(n) > uint64(r.remaining()) {
		return "", fmt.Errorf("%w: truncated string len=%d rem=%d", ErrInvalidMessage, n, r.remaining())
	}
	if n == 0 {
		return "", nil
	}
	s := string(r.b[r.off : r.off+int(n)])
	r.off += int(n)
	return s, nil
}

func (r *binReader) getWALRecord() (wal.Record, error) {
	recType, err := r.getUint8()
	if err != nil {
		return wal.Record{}, err
	}
	shardID, err := r.getUint32()
	if err != nil {
		return wal.Record{}, err
	}
	term, err := r.getUint64()
	if err != nil {
		return wal.Record{}, err
	}
	lsn, err := r.getUint64()
	if err != nil {
		return wal.Record{}, err
	}
	prefixHash, err := r.getUint64()
	if err != nil {
		return wal.Record{}, err
	}
	payload, err := r.getBytes()
	if err != nil {
		return wal.Record{}, err
	}
	return wal.Record{
		Type:       wal.RecordType(recType),
		ShardID:    shardID,
		Term:       term,
		LSN:        lsn,
		PrefixHash: prefixHash,
		Payload:    payload,
	}, nil
}

// EncodeReplBatch encodes a ReplBatchMsg to compact binary form.
func EncodeReplBatch(m ReplBatchMsg) []byte {
	return encodeReplBatchInto(nil, m)
}

func encodeReplBatchInto(dst []byte, m ReplBatchMsg) []byte {
	hint := 73
	for i := range m.Records {
		hint += 33 + len(m.Records[i].Payload)
	}
	w := newBinWriterInto(dst, hint)
	w.putUint32(m.ShardID)
	w.putUint64(m.Epoch)
	w.putUint64(m.Term)
	w.putUint64(m.PrevLSN)
	w.putUint64(m.PrevPrefixHash)
	w.putUint32(uint32(len(m.Records)))
	for i := range m.Records {
		w.putWALRecord(m.Records[i])
	}
	w.putUint64(m.LeaderCommittedLSN)
	w.putUint64(m.TruncateToLSN)
	w.putUint64(m.TruncateToTerm)
	w.putUint64(m.TruncateToHash)
	w.putBool(m.Pipelined)
	return w.buf
}

// DecodeReplBatch decodes a binary ReplBatchMsg.
func DecodeReplBatch(b []byte) (ReplBatchMsg, error) {
	r := newBinReader(b)
	var m ReplBatchMsg
	var err error
	if m.ShardID, err = r.getUint32(); err != nil {
		return m, err
	}
	if m.Epoch, err = r.getUint64(); err != nil {
		return m, err
	}
	if m.Term, err = r.getUint64(); err != nil {
		return m, err
	}
	if m.PrevLSN, err = r.getUint64(); err != nil {
		return m, err
	}
	if m.PrevPrefixHash, err = r.getUint64(); err != nil {
		return m, err
	}
	count, err := r.getUint32()
	if err != nil {
		return m, err
	}
	if uint64(count) > uint64(r.remaining()/33+1) || count > math.MaxInt32 {
		return m, fmt.Errorf("%w: implausible record count %d", ErrInvalidMessage, count)
	}
	if count > 0 {
		m.Records = make([]wal.Record, count)
		for i := range count {
			rec, err := r.getWALRecord()
			if err != nil {
				return m, err
			}
			m.Records[i] = rec
		}
	}
	if m.LeaderCommittedLSN, err = r.getUint64(); err != nil {
		return m, err
	}
	if m.TruncateToLSN, err = r.getUint64(); err != nil {
		return m, err
	}
	if m.TruncateToTerm, err = r.getUint64(); err != nil {
		return m, err
	}
	if m.TruncateToHash, err = r.getUint64(); err != nil {
		return m, err
	}
	if m.Pipelined, err = r.getBool(); err != nil {
		return m, err
	}
	if err := r.checkDone(); err != nil {
		return m, err
	}
	return m, nil
}

// EncodeReplAck encodes a ReplAckMsg to compact binary form.
func EncodeReplAck(m ReplAckMsg) []byte {
	return encodeReplAckInto(nil, m)
}

func replAckWireSize(m *ReplAckMsg) int {
	return 84 + len(m.ErrMsg) + len(m.BootID) + len(m.Anchors)*24
}

func encodeReplAckInto(dst []byte, m ReplAckMsg) []byte {
	w := newBinWriterInto(dst, replAckWireSize(&m))
	w.putUint32(m.ShardID)
	w.putUint64(m.Epoch)
	w.putUint64(m.Term)
	w.putBool(m.OK)
	w.putBool(m.NeedCatchup)
	w.putUint64(m.LastTerm)
	w.putUint64(m.DurableLSN)
	w.putUint64(m.AppliedLSN)
	w.putUint64(m.PrefixHash)
	w.putUint64(m.ApplyLatencyUS)
	w.putString(m.ErrMsg)
	w.putString(m.BootID)
	w.putBool(m.NeedTruncate)
	w.putUint32(uint32(len(m.Anchors)))
	for _, a := range m.Anchors {
		w.putUint64(a.LSN)
		w.putUint64(a.Term)
		w.putUint64(a.PrefixHash)
	}
	w.putUint64(m.QueueWaitLatencyUS)
	w.putUint8(uint8(m.OverloadReason))
	return w.buf
}

func encodeReplAckMaybePooled(poolResp bool, m ReplAckMsg) ([]byte, *[]byte) {
	if !poolResp {
		return encodeReplAckInto(nil, m), nil
	}
	bp := acquireBinBuf(replAckWireSize(&m))
	b := encodeReplAckInto((*bp)[:0], m)
	*bp = b
	return b, bp
}

// DecodeReplAck decodes a binary ReplAckMsg.
func DecodeReplAck(b []byte) (ReplAckMsg, error) {
	r := newBinReader(b)
	var m ReplAckMsg
	var err error
	if m.ShardID, err = r.getUint32(); err != nil {
		return m, err
	}
	if m.Epoch, err = r.getUint64(); err != nil {
		return m, err
	}
	if m.Term, err = r.getUint64(); err != nil {
		return m, err
	}
	if m.OK, err = r.getBool(); err != nil {
		return m, err
	}
	if m.NeedCatchup, err = r.getBool(); err != nil {
		return m, err
	}
	if m.LastTerm, err = r.getUint64(); err != nil {
		return m, err
	}
	if m.DurableLSN, err = r.getUint64(); err != nil {
		return m, err
	}
	if m.AppliedLSN, err = r.getUint64(); err != nil {
		return m, err
	}
	if m.PrefixHash, err = r.getUint64(); err != nil {
		return m, err
	}
	if m.ApplyLatencyUS, err = r.getUint64(); err != nil {
		return m, err
	}
	if m.ErrMsg, err = r.getString(); err != nil {
		return m, err
	}
	if m.BootID, err = r.getString(); err != nil {
		return m, err
	}
	if m.NeedTruncate, err = r.getBool(); err != nil {
		return m, err
	}
	numAnchors, err := r.getUint32()
	if err != nil {
		return m, err
	}
	if uint64(numAnchors) > uint64(r.remaining()/24+1) || numAnchors > math.MaxInt32 {
		return m, fmt.Errorf("%w: implausible anchor count %d", ErrInvalidMessage, numAnchors)
	}
	if numAnchors > 0 {
		m.Anchors = make([]LogAnchor, numAnchors)
		for i := range numAnchors {
			var a LogAnchor
			if a.LSN, err = r.getUint64(); err != nil {
				return m, err
			}
			if a.Term, err = r.getUint64(); err != nil {
				return m, err
			}
			if a.PrefixHash, err = r.getUint64(); err != nil {
				return m, err
			}
			m.Anchors[i] = a
		}
	}
	if m.QueueWaitLatencyUS, err = r.getUint64(); err != nil {
		return m, err
	}
	reason, err := r.getUint8()
	if err != nil {
		return m, err
	}
	m.OverloadReason = shard.OverloadReason(reason)
	if err := r.checkDone(); err != nil {
		return m, err
	}
	return m, nil
}

const catchupStartReqExtTagHasLocalData uint8 = 1

// deltaStreamFlag leaves streaming off when an older peer sends no
// extension.  an incomplete extension cannot select a transfer mode.
func (r *binReader) deltaStreamFlag() (bool, error) {
	ext, ok, err := r.readExtension()
	if err != nil || !ok {
		return false, err
	}
	flag, err := ext.getBool()
	if err != nil {
		return false, err
	}
	return flag, ext.checkDone()
}

// catchupStartReqExt decodes the optional CatchupStartReqMsg extension block.
// Older peers omit the extension (both flags false); pre-A2 peers send only
// the 1-byte SupportsDeltaStream flag; A2 peers append TLV fields (tag 1 =
// HasLocalData) after SupportsDeltaStream.
func (r *binReader) catchupStartReqExt() (supportsDeltaStream, hasLocalData bool, err error) {
	ext, ok, err := r.readExtension()
	if err != nil || !ok {
		return false, false, err
	}
	supportsDeltaStream, err = ext.getBool()
	if err != nil {
		return false, false, err
	}
	for ext.remaining() >= 5 {
		tag, _ := ext.getUint8()
		n, _ := ext.getUint32()
		if uint64(n) > uint64(ext.remaining()) {
			return false, false, fmt.Errorf("%w: truncated ext field tag=%d len=%d rem=%d", ErrInvalidMessage, tag, n, ext.remaining())
		}
		val := ext.b[ext.off : ext.off+int(n)]
		ext.off += int(n)
		switch tag {
		case catchupStartReqExtTagHasLocalData:
			if len(val) != 1 {
				return false, false, fmt.Errorf("%w: invalid has_local_data len=%d", ErrInvalidMessage, len(val))
			}
			hasLocalData = val[0] != 0
		}
	}
	if err := ext.checkDone(); err != nil {
		return false, false, err
	}
	return supportsDeltaStream, hasLocalData, nil
}

// EncodeCatchupStartReq encodes a CatchupStartReqMsg.
func EncodeCatchupStartReq(m CatchupStartReqMsg) []byte {
	w := newBinWriter(76 + len(m.FollowerID) + len(m.FollowerAddr))
	w.putUint32(m.ShardID)
	w.putUint64(m.Epoch)
	w.putUint64(m.Term)
	w.putUint64(m.SessionID)
	w.putString(m.FollowerID)
	w.putString(m.FollowerAddr)
	w.putUint64(m.LocalTerm)
	w.putUint64(m.LocalLSN)
	w.putUint64(m.LocalPrefixHash)
	w.putBool(m.NeedsFullSnapshot)
	w.putBool(m.SkipLiveStream)
	w.putBool(m.PacePrewarm)
	w.putExtension(func(ext *binWriter) {
		ext.putBool(m.SupportsDeltaStream)
		if m.HasLocalData {
			ext.putExtField(catchupStartReqExtTagHasLocalData, []byte{1})
		}
	})
	return w.buf
}

// DecodeCatchupStartReq decodes a CatchupStartReqMsg.
func DecodeCatchupStartReq(b []byte) (CatchupStartReqMsg, error) {
	r := newBinReader(b)
	var m CatchupStartReqMsg
	var err error
	if m.ShardID, err = r.getUint32(); err != nil {
		return m, err
	}
	if m.Epoch, err = r.getUint64(); err != nil {
		return m, err
	}
	if m.Term, err = r.getUint64(); err != nil {
		return m, err
	}
	if m.SessionID, err = r.getUint64(); err != nil {
		return m, err
	}
	if m.FollowerID, err = r.getString(); err != nil {
		return m, err
	}
	if m.FollowerAddr, err = r.getString(); err != nil {
		return m, err
	}
	if m.LocalTerm, err = r.getUint64(); err != nil {
		return m, err
	}
	if m.LocalLSN, err = r.getUint64(); err != nil {
		return m, err
	}
	if m.LocalPrefixHash, err = r.getUint64(); err != nil {
		return m, err
	}
	if m.NeedsFullSnapshot, err = r.getBool(); err != nil {
		return m, err
	}
	if m.SkipLiveStream, err = r.getBool(); err != nil {
		return m, err
	}
	if m.PacePrewarm, err = r.getBool(); err != nil {
		return m, err
	}
	if m.SupportsDeltaStream, m.HasLocalData, err = r.catchupStartReqExt(); err != nil {
		return m, err
	}
	if err := r.checkDone(); err != nil {
		return m, err
	}
	return m, nil
}

// EncodeCatchupStartResp encodes a CatchupStartRespMsg.
func EncodeCatchupStartResp(m CatchupStartRespMsg) []byte {
	hint := 88 + len(m.EngineTag) + len(m.ErrMsg)
	for i := range m.DeltaRecords {
		hint += 33 + len(m.DeltaRecords[i].Payload)
	}
	w := newBinWriter(hint)
	w.putUint32(m.ShardID)
	w.putBool(m.OK)
	w.putUint64(m.SessionID)
	w.putUint64(m.Term)
	w.putUint64(m.SnapLSN)
	w.putUint64(m.PrefixHash)
	w.putString(m.EngineTag)
	w.putUint32(uint32(len(m.ColdBlocks)))
	for _, blk := range m.ColdBlocks {
		w.putUint32(blk.BlockID)
		w.putString(blk.Filename)
		w.putInt64(blk.Size)
		w.putUint32(blk.Checksum)
		w.putBool(blk.IsJumbo)
		w.putUint32(blk.BlockEpoch)
	}
	w.putString(m.ErrMsg)
	w.putBool(m.DeltaMode)
	w.putUint32(uint32(len(m.DeltaRecords)))
	for i := range m.DeltaRecords {
		w.putWALRecord(m.DeltaRecords[i])
	}
	w.putUint32(uint32(len(m.AuxSegments)))
	for _, seg := range m.AuxSegments {
		w.putString(seg.Filename)
		w.putInt64(seg.Size)
		w.putUint32(seg.Checksum)
		w.putString(seg.Kind)
		w.putUint64(seg.SegID)
	}
	w.putUint64(m.SnapshotInstanceID)
	w.putExtension(func(ext *binWriter) { ext.putBool(m.DeltaStream) })
	return w.buf
}

// DecodeCatchupStartResp decodes a CatchupStartRespMsg.
func DecodeCatchupStartResp(b []byte) (CatchupStartRespMsg, error) {
	r := newBinReader(b)
	var m CatchupStartRespMsg
	var err error
	if m.ShardID, err = r.getUint32(); err != nil {
		return m, err
	}
	if m.OK, err = r.getBool(); err != nil {
		return m, err
	}
	if m.SessionID, err = r.getUint64(); err != nil {
		return m, err
	}
	if m.Term, err = r.getUint64(); err != nil {
		return m, err
	}
	if m.SnapLSN, err = r.getUint64(); err != nil {
		return m, err
	}
	if m.PrefixHash, err = r.getUint64(); err != nil {
		return m, err
	}
	if m.EngineTag, err = r.getString(); err != nil {
		return m, err
	}
	numBlocks, err := r.getUint32()
	if err != nil {
		return m, err
	}
	if uint64(numBlocks) > uint64(r.remaining()/25+1) {
		return m, fmt.Errorf("%w: implausible block count %d", ErrInvalidMessage, numBlocks)
	}
	if numBlocks > 0 {
		m.ColdBlocks = make([]CatchupBlockInfo, numBlocks)
		for i := range numBlocks {
			var blk CatchupBlockInfo
			if blk.BlockID, err = r.getUint32(); err != nil {
				return m, err
			}
			if blk.Filename, err = r.getString(); err != nil {
				return m, err
			}
			if blk.Size, err = r.getInt64(); err != nil {
				return m, err
			}
			if blk.Checksum, err = r.getUint32(); err != nil {
				return m, err
			}
			if blk.IsJumbo, err = r.getBool(); err != nil {
				return m, err
			}
			if blk.BlockEpoch, err = r.getUint32(); err != nil {
				return m, err
			}
			m.ColdBlocks[i] = blk
		}
	}
	if m.ErrMsg, err = r.getString(); err != nil {
		return m, err
	}
	if m.DeltaMode, err = r.getBool(); err != nil {
		return m, err
	}
	numDelta, err := r.getUint32()
	if err != nil {
		return m, err
	}
	if uint64(numDelta) > uint64(r.remaining()/33+1) || numDelta > math.MaxInt32 {
		return m, fmt.Errorf("%w: implausible delta record count %d", ErrInvalidMessage, numDelta)
	}
	if numDelta > 0 {
		m.DeltaRecords = make([]wal.Record, numDelta)
		for i := range numDelta {
			rec, err := r.getWALRecord()
			if err != nil {
				return m, err
			}
			m.DeltaRecords[i] = rec
		}
	}
	numAux, err := r.getUint32()
	if err != nil {
		return m, err
	}
	if uint64(numAux) > uint64(r.remaining()/28+1) {
		return m, fmt.Errorf("%w: implausible aux count %d", ErrInvalidMessage, numAux)
	}
	if numAux > 0 {
		m.AuxSegments = make([]CatchupAuxInfo, numAux)
		for i := range numAux {
			var seg CatchupAuxInfo
			if seg.Filename, err = r.getString(); err != nil {
				return m, err
			}
			if seg.Size, err = r.getInt64(); err != nil {
				return m, err
			}
			if seg.Checksum, err = r.getUint32(); err != nil {
				return m, err
			}
			if seg.Kind, err = r.getString(); err != nil {
				return m, err
			}
			if seg.SegID, err = r.getUint64(); err != nil {
				return m, err
			}
			m.AuxSegments[i] = seg
		}
	}
	if m.SnapshotInstanceID, err = r.getUint64(); err != nil {
		return m, err
	}
	if m.DeltaStream, err = r.deltaStreamFlag(); err != nil {
		return m, err
	}
	if err := r.checkDone(); err != nil {
		return m, err
	}
	return m, nil
}

func EncodeCatchupDeltaChunkReq(m CatchupDeltaChunkReqMsg) []byte {
	w := newBinWriter(40 + len(m.FollowerID))
	w.putUint32(m.ShardID)
	w.putUint64(m.SessionID)
	w.putString(m.FollowerID)
	w.putUint64(m.Term)
	w.putUint64(m.FromLSN)
	w.putUint64(m.PrevPrefixHash)
	return w.buf
}

func DecodeCatchupDeltaChunkReq(b []byte) (CatchupDeltaChunkReqMsg, error) {
	r := newBinReader(b)
	var m CatchupDeltaChunkReqMsg
	var err error
	if m.ShardID, err = r.getUint32(); err != nil {
		return m, err
	}
	if m.SessionID, err = r.getUint64(); err != nil {
		return m, err
	}
	if m.FollowerID, err = r.getString(); err != nil {
		return m, err
	}
	if m.Term, err = r.getUint64(); err != nil {
		return m, err
	}
	if m.FromLSN, err = r.getUint64(); err != nil {
		return m, err
	}
	if m.PrevPrefixHash, err = r.getUint64(); err != nil {
		return m, err
	}
	return m, r.checkDone()
}

func EncodeCatchupDeltaChunkResp(m CatchupDeltaChunkRespMsg) []byte {
	hint := 31 + len(m.ErrMsg)
	for i := range m.Records {
		hint += replRecordHeaderBytes + len(m.Records[i].Payload)
	}
	w := newBinWriter(hint)
	w.putUint32(m.ShardID)
	w.putUint64(m.SessionID)
	w.putUint64(m.Term)
	w.putBool(m.OK)
	w.putBool(m.EOF)
	w.putBool(m.NeedSnapshot)
	w.putString(m.ErrMsg)
	w.putUint32(uint32(len(m.Records)))
	for i := range m.Records {
		w.putWALRecord(m.Records[i])
	}
	return w.buf
}

func DecodeCatchupDeltaChunkResp(b []byte) (CatchupDeltaChunkRespMsg, error) {
	r := newBinReader(b)
	var m CatchupDeltaChunkRespMsg
	var err error
	if m.ShardID, err = r.getUint32(); err != nil {
		return m, err
	}
	if m.SessionID, err = r.getUint64(); err != nil {
		return m, err
	}
	if m.Term, err = r.getUint64(); err != nil {
		return m, err
	}
	if m.OK, err = r.getBool(); err != nil {
		return m, err
	}
	if m.EOF, err = r.getBool(); err != nil {
		return m, err
	}
	if m.NeedSnapshot, err = r.getBool(); err != nil {
		return m, err
	}
	if m.ErrMsg, err = r.getString(); err != nil {
		return m, err
	}
	count, err := r.getUint32()
	if err != nil {
		return m, err
	}
	// bound the record reader before it allocates any payloads.  the
	// rest of the frame can contain fields from a newer peer.
	size := min(r.remaining(), maxCatchupDeltaChunkBytes)
	if count > uint32(size/replRecordHeaderBytes) {
		return m, fmt.Errorf("%w: implausible delta chunk record count %d", ErrInvalidMessage, count)
	}
	if count > 0 {
		records := newBinReader(r.b[r.off : r.off+size])
		m.Records = make([]wal.Record, count)
		for i := range m.Records {
			if m.Records[i], err = records.getWALRecord(); err != nil {
				return m, err
			}
		}
		r.off += records.off
	}
	return m, r.checkDone()
}

// EncodeCatchupLiveBatch encodes a CatchupLiveBatchMsg.
func EncodeCatchupLiveBatch(m CatchupLiveBatchMsg) []byte {
	hint := 60
	for i := range m.Records {
		hint += 33 + len(m.Records[i].Payload)
	}
	w := newBinWriter(hint)
	w.putUint32(m.ShardID)
	w.putUint64(m.SessionID)
	w.putUint64(m.Term)
	w.putUint64(m.BaseTerm)
	w.putUint64(m.BaseLSN)
	w.putUint64(m.BasePrefixHash)
	w.putUint32(uint32(len(m.Records)))
	for i := range m.Records {
		w.putWALRecord(m.Records[i])
	}
	w.putUint64(m.LeaderCommittedLSN)
	return w.buf
}

// DecodeCatchupLiveBatch decodes a CatchupLiveBatchMsg.
func DecodeCatchupLiveBatch(b []byte) (CatchupLiveBatchMsg, error) {
	r := newBinReader(b)
	var m CatchupLiveBatchMsg
	var err error
	if m.ShardID, err = r.getUint32(); err != nil {
		return m, err
	}
	if m.SessionID, err = r.getUint64(); err != nil {
		return m, err
	}
	if m.Term, err = r.getUint64(); err != nil {
		return m, err
	}
	if m.BaseTerm, err = r.getUint64(); err != nil {
		return m, err
	}
	if m.BaseLSN, err = r.getUint64(); err != nil {
		return m, err
	}
	if m.BasePrefixHash, err = r.getUint64(); err != nil {
		return m, err
	}
	count, err := r.getUint32()
	if err != nil {
		return m, err
	}
	if uint64(count) > uint64(r.remaining()/33+1) {
		return m, fmt.Errorf("%w: implausible live record count %d", ErrInvalidMessage, count)
	}
	if count > 0 {
		m.Records = make([]wal.Record, count)
		for i := range count {
			rec, err := r.getWALRecord()
			if err != nil {
				return m, err
			}
			m.Records[i] = rec
		}
	}
	if m.LeaderCommittedLSN, err = r.getUint64(); err != nil {
		return m, err
	}
	if err := r.checkDone(); err != nil {
		return m, err
	}
	return m, nil
}

// EncodeCatchupLiveAck encodes a CatchupLiveAckMsg.
func EncodeCatchupLiveAck(m CatchupLiveAckMsg) []byte {
	w := newBinWriter(28 + len(m.ErrMsg))
	w.putUint32(m.ShardID)
	w.putUint64(m.SessionID)
	w.putBool(m.OK)
	w.putUint64(m.LastLSN)
	w.putString(m.ErrMsg)
	return w.buf
}

// DecodeCatchupLiveAck decodes a CatchupLiveAckMsg.
func DecodeCatchupLiveAck(b []byte) (CatchupLiveAckMsg, error) {
	r := newBinReader(b)
	var m CatchupLiveAckMsg
	var err error
	if m.ShardID, err = r.getUint32(); err != nil {
		return m, err
	}
	if m.SessionID, err = r.getUint64(); err != nil {
		return m, err
	}
	if m.OK, err = r.getBool(); err != nil {
		return m, err
	}
	if m.LastLSN, err = r.getUint64(); err != nil {
		return m, err
	}
	if m.ErrMsg, err = r.getString(); err != nil {
		return m, err
	}
	if err := r.checkDone(); err != nil {
		return m, err
	}
	return m, nil
}

// EncodeCatchupChunkReq encodes a CatchupChunkReqMsg.
func EncodeCatchupChunkReq(m CatchupChunkReqMsg) []byte {
	w := newBinWriter(28 + len(m.Filename))
	w.putUint32(m.ShardID)
	w.putUint64(m.SessionID)
	w.putString(m.Filename)
	w.putInt64(m.Offset)
	w.putInt32(m.Length)
	return w.buf
}

// DecodeCatchupChunkReq decodes a CatchupChunkReqMsg.
func DecodeCatchupChunkReq(b []byte) (CatchupChunkReqMsg, error) {
	r := newBinReader(b)
	var m CatchupChunkReqMsg
	var err error
	if m.ShardID, err = r.getUint32(); err != nil {
		return m, err
	}
	if m.SessionID, err = r.getUint64(); err != nil {
		return m, err
	}
	if m.Filename, err = r.getString(); err != nil {
		return m, err
	}
	if m.Offset, err = r.getInt64(); err != nil {
		return m, err
	}
	if m.Length, err = r.getInt32(); err != nil {
		return m, err
	}
	if err := r.checkDone(); err != nil {
		return m, err
	}
	return m, nil
}

// EncodeCatchupChunkResp encodes a CatchupChunkRespMsg.
func EncodeCatchupChunkResp(m CatchupChunkRespMsg) []byte {
	w := newBinWriter(24 + len(m.Data) + len(m.ErrMsg))
	w.putUint32(m.ShardID)
	w.putUint64(m.SessionID)
	w.putBool(m.OK)
	w.putBytes(m.Data)
	w.putBool(m.EOF)
	w.putString(m.ErrMsg)
	return w.buf
}

// DecodeCatchupChunkResp decodes a CatchupChunkRespMsg.
func DecodeCatchupChunkResp(b []byte) (CatchupChunkRespMsg, error) {
	r := newBinReader(b)
	var m CatchupChunkRespMsg
	var err error
	if m.ShardID, err = r.getUint32(); err != nil {
		return m, err
	}
	if m.SessionID, err = r.getUint64(); err != nil {
		return m, err
	}
	if m.OK, err = r.getBool(); err != nil {
		return m, err
	}
	if m.Data, err = r.getBytes(); err != nil {
		return m, err
	}
	if m.EOF, err = r.getBool(); err != nil {
		return m, err
	}
	if m.ErrMsg, err = r.getString(); err != nil {
		return m, err
	}
	if err := r.checkDone(); err != nil {
		return m, err
	}
	return m, nil
}

// EncodeCatchupDoneReq encodes a CatchupDoneReqMsg.
func EncodeCatchupDoneReq(m CatchupDoneReqMsg) []byte {
	w := newBinWriter(32 + len(m.FollowerID) + len(m.FollowerBootID))
	w.putUint32(m.ShardID)
	w.putUint64(m.SessionID)
	w.putString(m.FollowerID)
	w.putUint64(m.AppliedLSN)
	w.putBool(m.Abort)
	w.putString(m.FollowerBootID)
	return w.buf
}

// DecodeCatchupDoneReq decodes a CatchupDoneReqMsg.
func DecodeCatchupDoneReq(b []byte) (CatchupDoneReqMsg, error) {
	r := newBinReader(b)
	var m CatchupDoneReqMsg
	var err error
	if m.ShardID, err = r.getUint32(); err != nil {
		return m, err
	}
	if m.SessionID, err = r.getUint64(); err != nil {
		return m, err
	}
	if m.FollowerID, err = r.getString(); err != nil {
		return m, err
	}
	if m.AppliedLSN, err = r.getUint64(); err != nil {
		return m, err
	}
	if m.Abort, err = r.getBool(); err != nil {
		return m, err
	}
	if m.FollowerBootID, err = r.getString(); err != nil {
		return m, err
	}
	if err := r.checkDone(); err != nil {
		return m, err
	}
	return m, nil
}

// EncodeCatchupDoneResp encodes a CatchupDoneRespMsg.
func EncodeCatchupDoneResp(m CatchupDoneRespMsg) []byte {
	w := newBinWriter(20 + len(m.ErrMsg))
	w.putUint32(m.ShardID)
	w.putUint64(m.SessionID)
	w.putBool(m.OK)
	w.putString(m.ErrMsg)
	return w.buf
}

// DecodeCatchupDoneResp decodes a CatchupDoneRespMsg.
func DecodeCatchupDoneResp(b []byte) (CatchupDoneRespMsg, error) {
	r := newBinReader(b)
	var m CatchupDoneRespMsg
	var err error
	if m.ShardID, err = r.getUint32(); err != nil {
		return m, err
	}
	if m.SessionID, err = r.getUint64(); err != nil {
		return m, err
	}
	if m.OK, err = r.getBool(); err != nil {
		return m, err
	}
	if m.ErrMsg, err = r.getString(); err != nil {
		return m, err
	}
	if err := r.checkDone(); err != nil {
		return m, err
	}
	return m, nil
}

// EncodeTransferPrimaryReq encodes a TransferPrimaryReqMsg.
func EncodeTransferPrimaryReq(m TransferPrimaryReqMsg) []byte {
	w := newBinWriter(16 + len(m.TargetNodeID))
	w.putUint32(m.ShardID)
	w.putUint64(m.ExpectedTerm)
	w.putString(m.TargetNodeID)
	return w.buf
}

// DecodeTransferPrimaryReq decodes a TransferPrimaryReqMsg.
func DecodeTransferPrimaryReq(b []byte) (TransferPrimaryReqMsg, error) {
	r := newBinReader(b)
	var m TransferPrimaryReqMsg
	var err error
	if m.ShardID, err = r.getUint32(); err != nil {
		return m, err
	}
	if m.ExpectedTerm, err = r.getUint64(); err != nil {
		return m, err
	}
	if m.TargetNodeID, err = r.getString(); err != nil {
		return m, err
	}
	if err := r.checkDone(); err != nil {
		return m, err
	}
	return m, nil
}

// EncodeTransferPrimaryResp encodes a TransferPrimaryRespMsg.
func EncodeTransferPrimaryResp(m TransferPrimaryRespMsg) []byte {
	w := newBinWriter(16 + len(m.Err.Msg) + len(m.Err.Data))
	w.putUint32(m.ShardID)
	w.putBool(m.OK)
	w.putWireError(m.Err)
	return w.buf
}

// DecodeTransferPrimaryResp decodes a TransferPrimaryRespMsg.
func DecodeTransferPrimaryResp(b []byte) (TransferPrimaryRespMsg, error) {
	r := newBinReader(b)
	var m TransferPrimaryRespMsg
	var err error
	if m.ShardID, err = r.getUint32(); err != nil {
		return m, err
	}
	if m.OK, err = r.getBool(); err != nil {
		return m, err
	}
	if m.Err, err = r.getWireError(); err != nil {
		return m, err
	}
	if err := r.checkDone(); err != nil {
		return m, err
	}
	return m, nil
}

// EncodePrimaryShrinkReq encodes a PrimaryShrinkReqMsg.
func EncodePrimaryShrinkReq(m PrimaryShrinkReqMsg) []byte {
	w := newBinWriter(24 + len(m.TargetNodeID))
	w.putUint32(m.ShardID)
	w.putUint64(m.ExpectedTerm)
	w.putUint64(m.ExpectedEpoch)
	w.putString(m.TargetNodeID)
	return w.buf
}

// DecodePrimaryShrinkReq decodes a PrimaryShrinkReqMsg.
func DecodePrimaryShrinkReq(b []byte) (PrimaryShrinkReqMsg, error) {
	r := newBinReader(b)
	var m PrimaryShrinkReqMsg
	var err error
	if m.ShardID, err = r.getUint32(); err != nil {
		return m, err
	}
	if m.ExpectedTerm, err = r.getUint64(); err != nil {
		return m, err
	}
	if m.ExpectedEpoch, err = r.getUint64(); err != nil {
		return m, err
	}
	if m.TargetNodeID, err = r.getString(); err != nil {
		return m, err
	}
	if err := r.checkDone(); err != nil {
		return m, err
	}
	return m, nil
}

// EncodePrimaryShrinkResp encodes a PrimaryShrinkRespMsg.
func EncodePrimaryShrinkResp(m PrimaryShrinkRespMsg) []byte {
	w := newBinWriter(16 + len(m.Err.Msg) + len(m.Err.Data))
	w.putUint32(m.ShardID)
	w.putBool(m.OK)
	w.putWireError(m.Err)
	return w.buf
}

// DecodePrimaryShrinkResp decodes a PrimaryShrinkRespMsg.
func DecodePrimaryShrinkResp(b []byte) (PrimaryShrinkRespMsg, error) {
	r := newBinReader(b)
	var m PrimaryShrinkRespMsg
	var err error
	if m.ShardID, err = r.getUint32(); err != nil {
		return m, err
	}
	if m.OK, err = r.getBool(); err != nil {
		return m, err
	}
	if m.Err, err = r.getWireError(); err != nil {
		return m, err
	}
	if err := r.checkDone(); err != nil {
		return m, err
	}
	return m, nil
}

// EncodeLeaderTimeoutShrinkReq encodes a LeaderTimeoutShrinkReqMsg.
func EncodeLeaderTimeoutShrinkReq(m LeaderTimeoutShrinkReqMsg) []byte {
	w := newBinWriter(32 + len(m.FollowerID) + len(m.ProposerNodeID) + len(m.ProposerBootID))
	w.putUint32(m.ShardID)
	w.putString(m.FollowerID)
	w.putString(m.ProposerNodeID)
	w.putString(m.ProposerBootID)
	w.putUint64(m.ExpectedTerm)
	w.putUint64(m.ExpectedEpoch)
	return w.buf
}

// DecodeLeaderTimeoutShrinkReq decodes a LeaderTimeoutShrinkReqMsg.
func DecodeLeaderTimeoutShrinkReq(b []byte) (LeaderTimeoutShrinkReqMsg, error) {
	r := newBinReader(b)
	var m LeaderTimeoutShrinkReqMsg
	var err error
	if m.ShardID, err = r.getUint32(); err != nil {
		return m, err
	}
	if m.FollowerID, err = r.getString(); err != nil {
		return m, err
	}
	if m.ProposerNodeID, err = r.getString(); err != nil {
		return m, err
	}
	if m.ProposerBootID, err = r.getString(); err != nil {
		return m, err
	}
	if m.ExpectedTerm, err = r.getUint64(); err != nil {
		return m, err
	}
	if m.ExpectedEpoch, err = r.getUint64(); err != nil {
		return m, err
	}
	if err := r.checkDone(); err != nil {
		return m, err
	}
	return m, nil
}

// EncodeLeaderTimeoutShrinkResp encodes a LeaderTimeoutShrinkRespMsg.
func EncodeLeaderTimeoutShrinkResp(m LeaderTimeoutShrinkRespMsg) []byte {
	w := newBinWriter(16 + len(m.Err.Msg) + len(m.Err.Data))
	w.putUint32(m.ShardID)
	w.putBool(m.OK)
	w.putWireError(m.Err)
	return w.buf
}

// DecodeLeaderTimeoutShrinkResp decodes a LeaderTimeoutShrinkRespMsg.
func DecodeLeaderTimeoutShrinkResp(b []byte) (LeaderTimeoutShrinkRespMsg, error) {
	r := newBinReader(b)
	var m LeaderTimeoutShrinkRespMsg
	var err error
	if m.ShardID, err = r.getUint32(); err != nil {
		return m, err
	}
	if m.OK, err = r.getBool(); err != nil {
		return m, err
	}
	if m.Err, err = r.getWireError(); err != nil {
		return m, err
	}
	if err := r.checkDone(); err != nil {
		return m, err
	}
	return m, nil
}

// EncodeIdemTombstoneReq encodes an IdemTombstoneReqMsg.
func EncodeIdemTombstoneReq(m IdemTombstoneReqMsg) []byte {
	w := newBinWriter(40 + len(m.AccountID) + len(m.IdemKey))
	w.putUint32(m.ShardID)
	w.putString(m.AccountID)
	w.putString(m.IdemKey)
	w.putInt64(m.OrigExpiresMS)
	w.buf = append(w.buf, m.RunID[:]...)
	return w.buf
}

// DecodeIdemTombstoneReq decodes an IdemTombstoneReqMsg.
func DecodeIdemTombstoneReq(b []byte) (IdemTombstoneReqMsg, error) {
	r := newBinReader(b)
	var m IdemTombstoneReqMsg
	var err error
	if m.ShardID, err = r.getUint32(); err != nil {
		return m, err
	}
	if m.AccountID, err = r.getString(); err != nil {
		return m, err
	}
	if m.IdemKey, err = r.getString(); err != nil {
		return m, err
	}
	if m.OrigExpiresMS, err = r.getInt64(); err != nil {
		return m, err
	}
	if r.remaining() < 16 {
		return m, fmt.Errorf("%w: truncated runID in IdemTombstoneReq", ErrInvalidMessage)
	}
	copy(m.RunID[:], r.b[r.off:r.off+16])
	r.off += 16
	if err := r.checkDone(); err != nil {
		return m, err
	}
	return m, nil
}

// EncodeIdemTombstoneResp encodes an IdemTombstoneRespMsg.
func EncodeIdemTombstoneResp(m IdemTombstoneRespMsg) []byte {
	w := newBinWriter(12 + len(m.ErrMsg))
	w.putUint32(m.ShardID)
	w.putBool(m.OK)
	w.putString(m.ErrMsg)
	return w.buf
}

// DecodeIdemTombstoneResp decodes an IdemTombstoneRespMsg.
func DecodeIdemTombstoneResp(b []byte) (IdemTombstoneRespMsg, error) {
	r := newBinReader(b)
	var m IdemTombstoneRespMsg
	var err error
	if m.ShardID, err = r.getUint32(); err != nil {
		return m, err
	}
	if m.OK, err = r.getBool(); err != nil {
		return m, err
	}
	if m.ErrMsg, err = r.getString(); err != nil {
		return m, err
	}
	if err := r.checkDone(); err != nil {
		return m, err
	}
	return m, nil
}

// EncodeNotPrimaryError encodes a NotPrimaryError to compact binary form.
func EncodeNotPrimaryError(e NotPrimaryError) []byte {
	w := newBinWriter(40 + len(e.PrimaryNode) + len(e.PrimaryAddr) + len(e.Reason))
	w.putUint32(e.ShardID)
	w.putString(e.PrimaryNode)
	w.putString(e.PrimaryAddr)
	w.putUint64(e.Epoch)
	w.putUint64(e.Term)
	w.putUint64(e.TableVersion)
	w.putString(e.Reason)
	return w.buf
}

// DecodeNotPrimaryError decodes a binary NotPrimaryError.
func DecodeNotPrimaryError(b []byte) (NotPrimaryError, error) {
	r := newBinReader(b)
	var e NotPrimaryError
	var err error
	if e.ShardID, err = r.getUint32(); err != nil {
		return e, err
	}
	if e.PrimaryNode, err = r.getString(); err != nil {
		return e, err
	}
	if e.PrimaryAddr, err = r.getString(); err != nil {
		return e, err
	}
	if e.Epoch, err = r.getUint64(); err != nil {
		return e, err
	}
	if e.Term, err = r.getUint64(); err != nil {
		return e, err
	}
	if e.TableVersion, err = r.getUint64(); err != nil {
		return e, err
	}
	if e.Reason, err = r.getString(); err != nil {
		return e, err
	}
	if err := r.checkDone(); err != nil {
		return e, err
	}
	return e, nil
}

// EncodeWrongShardError encodes a WrongShardError to compact binary form.
func EncodeWrongShardError(e WrongShardError) []byte {
	w := newBinWriter(24 + len(e.Reason))
	w.putUint32(e.ShardID)
	w.putUint32(e.ExpectedShardID)
	w.putUint64(e.TableVersion)
	w.putString(e.Reason)
	return w.buf
}

// DecodeWrongShardError decodes a binary WrongShardError.
func DecodeWrongShardError(b []byte) (WrongShardError, error) {
	r := newBinReader(b)
	var e WrongShardError
	var err error
	if e.ShardID, err = r.getUint32(); err != nil {
		return e, err
	}
	if e.ExpectedShardID, err = r.getUint32(); err != nil {
		return e, err
	}
	if e.TableVersion, err = r.getUint64(); err != nil {
		return e, err
	}
	if e.Reason, err = r.getString(); err != nil {
		return e, err
	}
	if err := r.checkDone(); err != nil {
		return e, err
	}
	return e, nil
}

// EncodePartitionMovedError encodes a PartitionMovedError to compact binary form.
func EncodePartitionMovedError(e PartitionMovedError) []byte {
	w := newBinWriter(24 + len(e.PrimaryAddr))
	w.putUint64(uint64(e.PartitionID))
	w.putUint32(e.OwnerGroupID)
	w.putUint64(uint64(e.OwnershipEpoch))
	w.putString(e.PrimaryAddr)
	return w.buf
}

// DecodePartitionMovedError decodes a binary PartitionMovedError.
func DecodePartitionMovedError(b []byte) (PartitionMovedError, error) {
	r := newBinReader(b)
	var e PartitionMovedError
	var err error
	pid, err := r.getUint64()
	if err != nil {
		return e, err
	}
	e.PartitionID = partition.PartitionID(pid)
	if e.OwnerGroupID, err = r.getUint32(); err != nil {
		return e, err
	}
	ep, err := r.getUint64()
	if err != nil {
		return e, err
	}
	e.OwnershipEpoch = partition.OwnershipEpoch(ep)
	if e.PrimaryAddr, err = r.getString(); err != nil {
		return e, err
	}
	if err := r.checkDone(); err != nil {
		return e, err
	}
	return e, nil
}
