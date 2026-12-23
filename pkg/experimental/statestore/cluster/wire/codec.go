package wire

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

func AcquireBinBuf(capHint int) *[]byte {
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

func ReleaseBinBuf(bp *[]byte) {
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

type BinWriter struct {
	Buf []byte
}

func (w *BinWriter) Bytes() []byte {
	return w.Buf
}

func NewBinWriter(capHint int) BinWriter {
	return BinWriter{Buf: make([]byte, 0, capHint)}
}

func newBinWriterInto(dst []byte, capHint int) BinWriter {
	if cap(dst) < capHint {
		dst = make([]byte, 0, capHint)
	} else {
		dst = dst[:0]
	}
	return BinWriter{Buf: dst}
}

func (w *BinWriter) PutBool(v bool) {
	if v {
		w.Buf = append(w.Buf, 1)
	} else {
		w.Buf = append(w.Buf, 0)
	}
}

func (w *BinWriter) PutUint8(v uint8) {
	w.Buf = append(w.Buf, v)
}

func (w *BinWriter) PutUint32(v uint32) {
	w.Buf = binary.LittleEndian.AppendUint32(w.Buf, v)
}

func (w *BinWriter) PutInt32(v int32) {
	w.PutUint32(uint32(v))
}

func (w *BinWriter) PutUint64(v uint64) {
	w.Buf = binary.LittleEndian.AppendUint64(w.Buf, v)
}

func (w *BinWriter) PutInt64(v int64) {
	w.PutUint64(uint64(v))
}

func (w *BinWriter) PutBytes(b []byte) {
	w.PutUint32(uint32(len(b)))
	w.Buf = append(w.Buf, b...)
}

func (w *BinWriter) PutString(s string) {
	w.PutUint32(uint32(len(s)))
	w.Buf = append(w.Buf, s...)
}

func (w *BinWriter) putWALRecord(r wal.Record) {
	w.PutUint8(uint8(r.Type))
	w.PutUint32(r.ShardID)
	w.PutUint64(r.Term)
	w.PutUint64(r.LSN)
	w.PutUint64(r.PrefixHash)
	w.PutBytes(r.Payload)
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
func (w *BinWriter) PutExtension(fn func(*BinWriter)) {
	lenOff := len(w.Buf)
	w.PutUint32(0)
	start := len(w.Buf)
	if fn != nil {
		fn(w)
	}
	binary.LittleEndian.PutUint32(w.Buf[lenOff:lenOff+4], uint32(len(w.Buf)-start))
}

// putExtField appends a single TLV (1-byte tag, uint32 length, value bytes)
// optional extension field. Use inside a putExtension block or at the tail of
// a message when independent optional fields may be added or selectively omitted.
func (w *BinWriter) PutExtField(tag uint8, val []byte) {
	w.PutUint8(tag)
	w.PutBytes(val)
}

type BinReader struct {
	B   []byte
	Off int
}

func NewBinReader(b []byte) BinReader {
	return BinReader{B: b}
}

func (r *BinReader) Remaining() int {
	return len(r.B) - r.Off
}

// checkExact verifies that the entire buffer was consumed with no trailing
// bytes. Use for snapshots and on-disk persistence payloads where unexpected
// trailing bytes indicate corruption rather than a newer wire peer.
func (r *BinReader) CheckExact() error {
	if r.Off != len(r.B) {
		return fmt.Errorf("%w: %d trailing bytes", ErrInvalidMessage, len(r.B)-r.Off)
	}
	return nil
}

// checkDone finishes decoding a wire RPC payload. Unknown trailing bytes from
// newer peers are skipped cleanly and counted in CodecTrailingBytesIgnored so
// appending fields to existing RPCs remains forward-compatible across rolling
// upgrades.
func (r *BinReader) CheckDone() error {
	if rem := len(r.B) - r.Off; rem > 0 {
		codecTrailingBytesIgnored.Add(uint64(rem))
		r.Off = len(r.B)
	}
	return nil
}

// readExtension reads a length-prefixed extension block written by putExtension.
// If no bytes remain (older sender), it returns (binReader{}, false, nil).
// If a truncated length header or body is present, it returns ErrInvalidMessage.
func (r *BinReader) ReadExtension() (BinReader, bool, error) {
	if r.Remaining() == 0 {
		return BinReader{}, false, nil
	}
	n, err := r.GetUint32()
	if err != nil {
		return BinReader{}, false, err
	}
	if uint64(n) > uint64(r.Remaining()) {
		return BinReader{}, false, fmt.Errorf("%w: truncated extension len=%d rem=%d", ErrInvalidMessage, n, r.Remaining())
	}
	ext := r.B[r.Off : r.Off+int(n)]
	r.Off += int(n)
	return NewBinReader(ext), true, nil
}

// readExtFields reads all remaining TLV extension fields written by putExtField,
// invoking fn for each (tag, val). Each val slice aliases the underlying input
// buffer r.b and must be cloned by fn if retained beyond the callback. Unknown
// tags can be ignored in fn (or fn may be nil to validate and skip all
// remaining TLV entries). Truncated headers or values fail with
// ErrInvalidMessage.
func (r *BinReader) ReadExtFields(fn func(tag uint8, val []byte) error) error {
	for r.Remaining() > 0 {
		tag, err := r.GetUint8()
		if err != nil {
			return err
		}
		n, err := r.GetUint32()
		if err != nil {
			return err
		}
		if uint64(n) > uint64(r.Remaining()) {
			return fmt.Errorf("%w: truncated ext field tag=%d len=%d rem=%d", ErrInvalidMessage, tag, n, r.Remaining())
		}
		var val []byte
		if n > 0 {
			val = r.B[r.Off : r.Off+int(n)]
			r.Off += int(n)
		}
		if fn != nil {
			if err := fn(tag, val); err != nil {
				return err
			}
		}
	}
	return nil
}

func (r *BinReader) GetBool() (bool, error) {
	v, err := r.GetUint8()
	if err != nil {
		return false, err
	}
	return v != 0, nil
}

func (r *BinReader) GetUint8() (uint8, error) {
	if r.Remaining() < 1 {
		return 0, fmt.Errorf("%w: truncated uint8", ErrInvalidMessage)
	}
	v := r.B[r.Off]
	r.Off++
	return v, nil
}

func (r *BinReader) GetUint32() (uint32, error) {
	if r.Remaining() < 4 {
		return 0, fmt.Errorf("%w: truncated uint32", ErrInvalidMessage)
	}
	v := binary.LittleEndian.Uint32(r.B[r.Off : r.Off+4])
	r.Off += 4
	return v, nil
}

func (r *BinReader) GetInt32() (int32, error) {
	v, err := r.GetUint32()
	return int32(v), err
}

func (r *BinReader) GetUint64() (uint64, error) {
	if r.Remaining() < 8 {
		return 0, fmt.Errorf("%w: truncated uint64", ErrInvalidMessage)
	}
	v := binary.LittleEndian.Uint64(r.B[r.Off : r.Off+8])
	r.Off += 8
	return v, nil
}

func (r *BinReader) GetInt64() (int64, error) {
	v, err := r.GetUint64()
	return int64(v), err
}

func (r *BinReader) GetBytes() ([]byte, error) {
	n, err := r.GetUint32()
	if err != nil {
		return nil, err
	}
	if uint64(n) > uint64(r.Remaining()) {
		return nil, fmt.Errorf("%w: truncated byte slice len=%d rem=%d", ErrInvalidMessage, n, r.Remaining())
	}
	if n == 0 {
		return nil, nil
	}
	out := make([]byte, n)
	copy(out, r.B[r.Off:r.Off+int(n)])
	r.Off += int(n)
	return out, nil
}

func (r *BinReader) GetString() (string, error) {
	n, err := r.GetUint32()
	if err != nil {
		return "", err
	}
	if uint64(n) > uint64(r.Remaining()) {
		return "", fmt.Errorf("%w: truncated string len=%d rem=%d", ErrInvalidMessage, n, r.Remaining())
	}
	if n == 0 {
		return "", nil
	}
	s := string(r.B[r.Off : r.Off+int(n)])
	r.Off += int(n)
	return s, nil
}

func (r *BinReader) getWALRecord() (wal.Record, error) {
	recType, err := r.GetUint8()
	if err != nil {
		return wal.Record{}, err
	}
	shardID, err := r.GetUint32()
	if err != nil {
		return wal.Record{}, err
	}
	term, err := r.GetUint64()
	if err != nil {
		return wal.Record{}, err
	}
	lsn, err := r.GetUint64()
	if err != nil {
		return wal.Record{}, err
	}
	prefixHash, err := r.GetUint64()
	if err != nil {
		return wal.Record{}, err
	}
	payload, err := r.GetBytes()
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
	return EncodeReplBatchInto(nil, m)
}

func EncodeReplBatchInto(dst []byte, m ReplBatchMsg) []byte {
	hint := 73
	for i := range m.Records {
		hint += 33 + len(m.Records[i].Payload)
	}
	w := newBinWriterInto(dst, hint)
	w.PutUint32(m.ShardID)
	w.PutUint64(m.Epoch)
	w.PutUint64(m.Term)
	w.PutUint64(m.PrevLSN)
	w.PutUint64(m.PrevPrefixHash)
	w.PutUint32(uint32(len(m.Records)))
	for i := range m.Records {
		w.putWALRecord(m.Records[i])
	}
	w.PutUint64(m.LeaderCommittedLSN)
	w.PutUint64(m.TruncateToLSN)
	w.PutUint64(m.TruncateToTerm)
	w.PutUint64(m.TruncateToHash)
	w.PutBool(m.Pipelined)
	return w.Buf
}

// DecodeReplBatch decodes a binary ReplBatchMsg.
func DecodeReplBatch(b []byte) (ReplBatchMsg, error) {
	r := NewBinReader(b)
	var m ReplBatchMsg
	var err error
	if m.ShardID, err = r.GetUint32(); err != nil {
		return m, err
	}
	if m.Epoch, err = r.GetUint64(); err != nil {
		return m, err
	}
	if m.Term, err = r.GetUint64(); err != nil {
		return m, err
	}
	if m.PrevLSN, err = r.GetUint64(); err != nil {
		return m, err
	}
	if m.PrevPrefixHash, err = r.GetUint64(); err != nil {
		return m, err
	}
	count, err := r.GetUint32()
	if err != nil {
		return m, err
	}
	if uint64(count) > uint64(r.Remaining()/33+1) || count > math.MaxInt32 {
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
	if m.LeaderCommittedLSN, err = r.GetUint64(); err != nil {
		return m, err
	}
	if m.TruncateToLSN, err = r.GetUint64(); err != nil {
		return m, err
	}
	if m.TruncateToTerm, err = r.GetUint64(); err != nil {
		return m, err
	}
	if m.TruncateToHash, err = r.GetUint64(); err != nil {
		return m, err
	}
	if m.Pipelined, err = r.GetBool(); err != nil {
		return m, err
	}
	if err := r.CheckDone(); err != nil {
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
	w.PutUint32(m.ShardID)
	w.PutUint64(m.Epoch)
	w.PutUint64(m.Term)
	w.PutBool(m.OK)
	w.PutBool(m.NeedCatchup)
	w.PutUint64(m.LastTerm)
	w.PutUint64(m.DurableLSN)
	w.PutUint64(m.AppliedLSN)
	w.PutUint64(m.PrefixHash)
	w.PutUint64(m.ApplyLatencyUS)
	w.PutString(m.ErrMsg)
	w.PutString(m.BootID)
	w.PutBool(m.NeedTruncate)
	w.PutUint32(uint32(len(m.Anchors)))
	for _, a := range m.Anchors {
		w.PutUint64(a.LSN)
		w.PutUint64(a.Term)
		w.PutUint64(a.PrefixHash)
	}
	w.PutUint64(m.QueueWaitLatencyUS)
	w.PutUint8(uint8(m.OverloadReason))
	return w.Buf
}

func EncodeReplAckMaybePooled(poolResp bool, m ReplAckMsg) ([]byte, *[]byte) {
	if !poolResp {
		return encodeReplAckInto(nil, m), nil
	}
	bp := AcquireBinBuf(replAckWireSize(&m))
	b := encodeReplAckInto((*bp)[:0], m)
	*bp = b
	return b, bp
}

// DecodeReplAck decodes a binary ReplAckMsg.
func DecodeReplAck(b []byte) (ReplAckMsg, error) {
	r := NewBinReader(b)
	var m ReplAckMsg
	var err error
	if m.ShardID, err = r.GetUint32(); err != nil {
		return m, err
	}
	if m.Epoch, err = r.GetUint64(); err != nil {
		return m, err
	}
	if m.Term, err = r.GetUint64(); err != nil {
		return m, err
	}
	if m.OK, err = r.GetBool(); err != nil {
		return m, err
	}
	if m.NeedCatchup, err = r.GetBool(); err != nil {
		return m, err
	}
	if m.LastTerm, err = r.GetUint64(); err != nil {
		return m, err
	}
	if m.DurableLSN, err = r.GetUint64(); err != nil {
		return m, err
	}
	if m.AppliedLSN, err = r.GetUint64(); err != nil {
		return m, err
	}
	if m.PrefixHash, err = r.GetUint64(); err != nil {
		return m, err
	}
	if m.ApplyLatencyUS, err = r.GetUint64(); err != nil {
		return m, err
	}
	if m.ErrMsg, err = r.GetString(); err != nil {
		return m, err
	}
	if m.BootID, err = r.GetString(); err != nil {
		return m, err
	}
	if m.NeedTruncate, err = r.GetBool(); err != nil {
		return m, err
	}
	numAnchors, err := r.GetUint32()
	if err != nil {
		return m, err
	}
	if uint64(numAnchors) > uint64(r.Remaining()/24+1) || numAnchors > math.MaxInt32 {
		return m, fmt.Errorf("%w: implausible anchor count %d", ErrInvalidMessage, numAnchors)
	}
	if numAnchors > 0 {
		m.Anchors = make([]LogAnchor, numAnchors)
		for i := range numAnchors {
			var a LogAnchor
			if a.LSN, err = r.GetUint64(); err != nil {
				return m, err
			}
			if a.Term, err = r.GetUint64(); err != nil {
				return m, err
			}
			if a.PrefixHash, err = r.GetUint64(); err != nil {
				return m, err
			}
			m.Anchors[i] = a
		}
	}
	if m.QueueWaitLatencyUS, err = r.GetUint64(); err != nil {
		return m, err
	}
	reason, err := r.GetUint8()
	if err != nil {
		return m, err
	}
	m.OverloadReason = shard.OverloadReason(reason)
	if err := r.CheckDone(); err != nil {
		return m, err
	}
	return m, nil
}

const catchupStartReqExtTagHasLocalData uint8 = 1

// deltaStreamFlag leaves streaming off when an older peer sends no
// extension.  an incomplete extension cannot select a transfer mode.
func (r *BinReader) deltaStreamFlag() (bool, error) {
	ext, ok, err := r.ReadExtension()
	if err != nil || !ok {
		return false, err
	}
	flag, err := ext.GetBool()
	if err != nil {
		return false, err
	}
	return flag, ext.CheckDone()
}

// catchupStartReqExt decodes the optional CatchupStartReqMsg extension block.
// Older peers omit the extension (both flags false); pre-A2 peers send only
// the 1-byte SupportsDeltaStream flag; A2 peers append TLV fields (tag 1 =
// HasLocalData) after SupportsDeltaStream.
func (r *BinReader) catchupStartReqExt() (supportsDeltaStream, hasLocalData bool, err error) {
	ext, ok, err := r.ReadExtension()
	if err != nil || !ok {
		return false, false, err
	}
	supportsDeltaStream, err = ext.GetBool()
	if err != nil {
		return false, false, err
	}
	for ext.Remaining() >= 5 {
		tag, _ := ext.GetUint8()
		n, _ := ext.GetUint32()
		if uint64(n) > uint64(ext.Remaining()) {
			return false, false, fmt.Errorf("%w: truncated ext field tag=%d len=%d rem=%d", ErrInvalidMessage, tag, n, ext.Remaining())
		}
		val := ext.B[ext.Off : ext.Off+int(n)]
		ext.Off += int(n)
		switch tag {
		case catchupStartReqExtTagHasLocalData:
			if len(val) != 1 {
				return false, false, fmt.Errorf("%w: invalid has_local_data len=%d", ErrInvalidMessage, len(val))
			}
			hasLocalData = val[0] != 0
		}
	}
	if err := ext.CheckDone(); err != nil {
		return false, false, err
	}
	return supportsDeltaStream, hasLocalData, nil
}

// EncodeCatchupStartReq encodes a CatchupStartReqMsg.
func EncodeCatchupStartReq(m CatchupStartReqMsg) []byte {
	w := NewBinWriter(76 + len(m.FollowerID) + len(m.FollowerAddr))
	w.PutUint32(m.ShardID)
	w.PutUint64(m.Epoch)
	w.PutUint64(m.Term)
	w.PutUint64(m.SessionID)
	w.PutString(m.FollowerID)
	w.PutString(m.FollowerAddr)
	w.PutUint64(m.LocalTerm)
	w.PutUint64(m.LocalLSN)
	w.PutUint64(m.LocalPrefixHash)
	w.PutBool(m.NeedsFullSnapshot)
	w.PutBool(m.SkipLiveStream)
	w.PutBool(m.PacePrewarm)
	w.PutExtension(func(ext *BinWriter) {
		ext.PutBool(m.SupportsDeltaStream)
		if m.HasLocalData {
			ext.PutExtField(catchupStartReqExtTagHasLocalData, []byte{1})
		}
	})
	return w.Buf
}

// DecodeCatchupStartReq decodes a CatchupStartReqMsg.
func DecodeCatchupStartReq(b []byte) (CatchupStartReqMsg, error) {
	r := NewBinReader(b)
	var m CatchupStartReqMsg
	var err error
	if m.ShardID, err = r.GetUint32(); err != nil {
		return m, err
	}
	if m.Epoch, err = r.GetUint64(); err != nil {
		return m, err
	}
	if m.Term, err = r.GetUint64(); err != nil {
		return m, err
	}
	if m.SessionID, err = r.GetUint64(); err != nil {
		return m, err
	}
	if m.FollowerID, err = r.GetString(); err != nil {
		return m, err
	}
	if m.FollowerAddr, err = r.GetString(); err != nil {
		return m, err
	}
	if m.LocalTerm, err = r.GetUint64(); err != nil {
		return m, err
	}
	if m.LocalLSN, err = r.GetUint64(); err != nil {
		return m, err
	}
	if m.LocalPrefixHash, err = r.GetUint64(); err != nil {
		return m, err
	}
	if m.NeedsFullSnapshot, err = r.GetBool(); err != nil {
		return m, err
	}
	if m.SkipLiveStream, err = r.GetBool(); err != nil {
		return m, err
	}
	if m.PacePrewarm, err = r.GetBool(); err != nil {
		return m, err
	}
	if m.SupportsDeltaStream, m.HasLocalData, err = r.catchupStartReqExt(); err != nil {
		return m, err
	}
	if err := r.CheckDone(); err != nil {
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
	w := NewBinWriter(hint)
	w.PutUint32(m.ShardID)
	w.PutBool(m.OK)
	w.PutUint64(m.SessionID)
	w.PutUint64(m.Term)
	w.PutUint64(m.SnapLSN)
	w.PutUint64(m.PrefixHash)
	w.PutString(m.EngineTag)
	w.PutUint32(uint32(len(m.ColdBlocks)))
	for _, blk := range m.ColdBlocks {
		w.PutUint32(blk.BlockID)
		w.PutString(blk.Filename)
		w.PutInt64(blk.Size)
		w.PutUint32(blk.Checksum)
		w.PutBool(blk.IsJumbo)
		w.PutUint32(blk.BlockEpoch)
	}
	w.PutString(m.ErrMsg)
	w.PutBool(m.DeltaMode)
	w.PutUint32(uint32(len(m.DeltaRecords)))
	for i := range m.DeltaRecords {
		w.putWALRecord(m.DeltaRecords[i])
	}
	w.PutUint32(uint32(len(m.AuxSegments)))
	for _, seg := range m.AuxSegments {
		w.PutString(seg.Filename)
		w.PutInt64(seg.Size)
		w.PutUint32(seg.Checksum)
		w.PutString(seg.Kind)
		w.PutUint64(seg.SegID)
	}
	w.PutUint64(m.SnapshotInstanceID)
	w.PutExtension(func(ext *BinWriter) { ext.PutBool(m.DeltaStream) })
	return w.Buf
}

// DecodeCatchupStartResp decodes a CatchupStartRespMsg.
func DecodeCatchupStartResp(b []byte) (CatchupStartRespMsg, error) {
	r := NewBinReader(b)
	var m CatchupStartRespMsg
	var err error
	if m.ShardID, err = r.GetUint32(); err != nil {
		return m, err
	}
	if m.OK, err = r.GetBool(); err != nil {
		return m, err
	}
	if m.SessionID, err = r.GetUint64(); err != nil {
		return m, err
	}
	if m.Term, err = r.GetUint64(); err != nil {
		return m, err
	}
	if m.SnapLSN, err = r.GetUint64(); err != nil {
		return m, err
	}
	if m.PrefixHash, err = r.GetUint64(); err != nil {
		return m, err
	}
	if m.EngineTag, err = r.GetString(); err != nil {
		return m, err
	}
	numBlocks, err := r.GetUint32()
	if err != nil {
		return m, err
	}
	if uint64(numBlocks) > uint64(r.Remaining()/25+1) {
		return m, fmt.Errorf("%w: implausible block count %d", ErrInvalidMessage, numBlocks)
	}
	if numBlocks > 0 {
		m.ColdBlocks = make([]CatchupBlockInfo, numBlocks)
		for i := range numBlocks {
			var blk CatchupBlockInfo
			if blk.BlockID, err = r.GetUint32(); err != nil {
				return m, err
			}
			if blk.Filename, err = r.GetString(); err != nil {
				return m, err
			}
			if blk.Size, err = r.GetInt64(); err != nil {
				return m, err
			}
			if blk.Checksum, err = r.GetUint32(); err != nil {
				return m, err
			}
			if blk.IsJumbo, err = r.GetBool(); err != nil {
				return m, err
			}
			if blk.BlockEpoch, err = r.GetUint32(); err != nil {
				return m, err
			}
			m.ColdBlocks[i] = blk
		}
	}
	if m.ErrMsg, err = r.GetString(); err != nil {
		return m, err
	}
	if m.DeltaMode, err = r.GetBool(); err != nil {
		return m, err
	}
	numDelta, err := r.GetUint32()
	if err != nil {
		return m, err
	}
	if uint64(numDelta) > uint64(r.Remaining()/33+1) || numDelta > math.MaxInt32 {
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
	numAux, err := r.GetUint32()
	if err != nil {
		return m, err
	}
	if uint64(numAux) > uint64(r.Remaining()/28+1) {
		return m, fmt.Errorf("%w: implausible aux count %d", ErrInvalidMessage, numAux)
	}
	if numAux > 0 {
		m.AuxSegments = make([]CatchupAuxInfo, numAux)
		for i := range numAux {
			var seg CatchupAuxInfo
			if seg.Filename, err = r.GetString(); err != nil {
				return m, err
			}
			if seg.Size, err = r.GetInt64(); err != nil {
				return m, err
			}
			if seg.Checksum, err = r.GetUint32(); err != nil {
				return m, err
			}
			if seg.Kind, err = r.GetString(); err != nil {
				return m, err
			}
			if seg.SegID, err = r.GetUint64(); err != nil {
				return m, err
			}
			m.AuxSegments[i] = seg
		}
	}
	if m.SnapshotInstanceID, err = r.GetUint64(); err != nil {
		return m, err
	}
	if m.DeltaStream, err = r.deltaStreamFlag(); err != nil {
		return m, err
	}
	if err := r.CheckDone(); err != nil {
		return m, err
	}
	return m, nil
}

func EncodeCatchupDeltaChunkReq(m CatchupDeltaChunkReqMsg) []byte {
	w := NewBinWriter(40 + len(m.FollowerID))
	w.PutUint32(m.ShardID)
	w.PutUint64(m.SessionID)
	w.PutString(m.FollowerID)
	w.PutUint64(m.Term)
	w.PutUint64(m.FromLSN)
	w.PutUint64(m.PrevPrefixHash)
	return w.Buf
}

func DecodeCatchupDeltaChunkReq(b []byte) (CatchupDeltaChunkReqMsg, error) {
	r := NewBinReader(b)
	var m CatchupDeltaChunkReqMsg
	var err error
	if m.ShardID, err = r.GetUint32(); err != nil {
		return m, err
	}
	if m.SessionID, err = r.GetUint64(); err != nil {
		return m, err
	}
	if m.FollowerID, err = r.GetString(); err != nil {
		return m, err
	}
	if m.Term, err = r.GetUint64(); err != nil {
		return m, err
	}
	if m.FromLSN, err = r.GetUint64(); err != nil {
		return m, err
	}
	if m.PrevPrefixHash, err = r.GetUint64(); err != nil {
		return m, err
	}
	return m, r.CheckDone()
}

func EncodeCatchupDeltaChunkResp(m CatchupDeltaChunkRespMsg) []byte {
	hint := 31 + len(m.ErrMsg)
	for i := range m.Records {
		hint += ReplRecordHeaderBytes + len(m.Records[i].Payload)
	}
	w := NewBinWriter(hint)
	w.PutUint32(m.ShardID)
	w.PutUint64(m.SessionID)
	w.PutUint64(m.Term)
	w.PutBool(m.OK)
	w.PutBool(m.EOF)
	w.PutBool(m.NeedSnapshot)
	w.PutString(m.ErrMsg)
	w.PutUint32(uint32(len(m.Records)))
	for i := range m.Records {
		w.putWALRecord(m.Records[i])
	}
	return w.Buf
}

func DecodeCatchupDeltaChunkResp(b []byte) (CatchupDeltaChunkRespMsg, error) {
	r := NewBinReader(b)
	var m CatchupDeltaChunkRespMsg
	var err error
	if m.ShardID, err = r.GetUint32(); err != nil {
		return m, err
	}
	if m.SessionID, err = r.GetUint64(); err != nil {
		return m, err
	}
	if m.Term, err = r.GetUint64(); err != nil {
		return m, err
	}
	if m.OK, err = r.GetBool(); err != nil {
		return m, err
	}
	if m.EOF, err = r.GetBool(); err != nil {
		return m, err
	}
	if m.NeedSnapshot, err = r.GetBool(); err != nil {
		return m, err
	}
	if m.ErrMsg, err = r.GetString(); err != nil {
		return m, err
	}
	count, err := r.GetUint32()
	if err != nil {
		return m, err
	}
	// bound the record reader before it allocates any payloads.  the
	// rest of the frame can contain fields from a newer peer.
	size := min(r.Remaining(), MaxCatchupDeltaChunkBytes)
	if count > uint32(size/ReplRecordHeaderBytes) {
		return m, fmt.Errorf("%w: implausible delta chunk record count %d", ErrInvalidMessage, count)
	}
	if count > 0 {
		records := NewBinReader(r.B[r.Off : r.Off+size])
		m.Records = make([]wal.Record, count)
		for i := range m.Records {
			if m.Records[i], err = records.getWALRecord(); err != nil {
				return m, err
			}
		}
		r.Off += records.Off
	}
	return m, r.CheckDone()
}

// EncodeCatchupLiveBatch encodes a CatchupLiveBatchMsg.
func EncodeCatchupLiveBatch(m CatchupLiveBatchMsg) []byte {
	hint := 60
	for i := range m.Records {
		hint += 33 + len(m.Records[i].Payload)
	}
	w := NewBinWriter(hint)
	w.PutUint32(m.ShardID)
	w.PutUint64(m.SessionID)
	w.PutUint64(m.Term)
	w.PutUint64(m.BaseTerm)
	w.PutUint64(m.BaseLSN)
	w.PutUint64(m.BasePrefixHash)
	w.PutUint32(uint32(len(m.Records)))
	for i := range m.Records {
		w.putWALRecord(m.Records[i])
	}
	w.PutUint64(m.LeaderCommittedLSN)
	return w.Buf
}

// DecodeCatchupLiveBatch decodes a CatchupLiveBatchMsg.
func DecodeCatchupLiveBatch(b []byte) (CatchupLiveBatchMsg, error) {
	r := NewBinReader(b)
	var m CatchupLiveBatchMsg
	var err error
	if m.ShardID, err = r.GetUint32(); err != nil {
		return m, err
	}
	if m.SessionID, err = r.GetUint64(); err != nil {
		return m, err
	}
	if m.Term, err = r.GetUint64(); err != nil {
		return m, err
	}
	if m.BaseTerm, err = r.GetUint64(); err != nil {
		return m, err
	}
	if m.BaseLSN, err = r.GetUint64(); err != nil {
		return m, err
	}
	if m.BasePrefixHash, err = r.GetUint64(); err != nil {
		return m, err
	}
	count, err := r.GetUint32()
	if err != nil {
		return m, err
	}
	if uint64(count) > uint64(r.Remaining()/33+1) {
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
	if m.LeaderCommittedLSN, err = r.GetUint64(); err != nil {
		return m, err
	}
	if err := r.CheckDone(); err != nil {
		return m, err
	}
	return m, nil
}

// EncodeCatchupLiveAck encodes a CatchupLiveAckMsg.
func EncodeCatchupLiveAck(m CatchupLiveAckMsg) []byte {
	w := NewBinWriter(28 + len(m.ErrMsg))
	w.PutUint32(m.ShardID)
	w.PutUint64(m.SessionID)
	w.PutBool(m.OK)
	w.PutUint64(m.LastLSN)
	w.PutString(m.ErrMsg)
	return w.Buf
}

// DecodeCatchupLiveAck decodes a CatchupLiveAckMsg.
func DecodeCatchupLiveAck(b []byte) (CatchupLiveAckMsg, error) {
	r := NewBinReader(b)
	var m CatchupLiveAckMsg
	var err error
	if m.ShardID, err = r.GetUint32(); err != nil {
		return m, err
	}
	if m.SessionID, err = r.GetUint64(); err != nil {
		return m, err
	}
	if m.OK, err = r.GetBool(); err != nil {
		return m, err
	}
	if m.LastLSN, err = r.GetUint64(); err != nil {
		return m, err
	}
	if m.ErrMsg, err = r.GetString(); err != nil {
		return m, err
	}
	if err := r.CheckDone(); err != nil {
		return m, err
	}
	return m, nil
}

// EncodeCatchupChunkReq encodes a CatchupChunkReqMsg.
func EncodeCatchupChunkReq(m CatchupChunkReqMsg) []byte {
	w := NewBinWriter(28 + len(m.Filename))
	w.PutUint32(m.ShardID)
	w.PutUint64(m.SessionID)
	w.PutString(m.Filename)
	w.PutInt64(m.Offset)
	w.PutInt32(m.Length)
	return w.Buf
}

// DecodeCatchupChunkReq decodes a CatchupChunkReqMsg.
func DecodeCatchupChunkReq(b []byte) (CatchupChunkReqMsg, error) {
	r := NewBinReader(b)
	var m CatchupChunkReqMsg
	var err error
	if m.ShardID, err = r.GetUint32(); err != nil {
		return m, err
	}
	if m.SessionID, err = r.GetUint64(); err != nil {
		return m, err
	}
	if m.Filename, err = r.GetString(); err != nil {
		return m, err
	}
	if m.Offset, err = r.GetInt64(); err != nil {
		return m, err
	}
	if m.Length, err = r.GetInt32(); err != nil {
		return m, err
	}
	if err := r.CheckDone(); err != nil {
		return m, err
	}
	return m, nil
}

// EncodeCatchupChunkResp encodes a CatchupChunkRespMsg.
func EncodeCatchupChunkResp(m CatchupChunkRespMsg) []byte {
	w := NewBinWriter(24 + len(m.Data) + len(m.ErrMsg))
	w.PutUint32(m.ShardID)
	w.PutUint64(m.SessionID)
	w.PutBool(m.OK)
	w.PutBytes(m.Data)
	w.PutBool(m.EOF)
	w.PutString(m.ErrMsg)
	return w.Buf
}

// DecodeCatchupChunkResp decodes a CatchupChunkRespMsg.
func DecodeCatchupChunkResp(b []byte) (CatchupChunkRespMsg, error) {
	r := NewBinReader(b)
	var m CatchupChunkRespMsg
	var err error
	if m.ShardID, err = r.GetUint32(); err != nil {
		return m, err
	}
	if m.SessionID, err = r.GetUint64(); err != nil {
		return m, err
	}
	if m.OK, err = r.GetBool(); err != nil {
		return m, err
	}
	if m.Data, err = r.GetBytes(); err != nil {
		return m, err
	}
	if m.EOF, err = r.GetBool(); err != nil {
		return m, err
	}
	if m.ErrMsg, err = r.GetString(); err != nil {
		return m, err
	}
	if err := r.CheckDone(); err != nil {
		return m, err
	}
	return m, nil
}

// EncodeCatchupDoneReq encodes a CatchupDoneReqMsg.
func EncodeCatchupDoneReq(m CatchupDoneReqMsg) []byte {
	w := NewBinWriter(32 + len(m.FollowerID) + len(m.FollowerBootID))
	w.PutUint32(m.ShardID)
	w.PutUint64(m.SessionID)
	w.PutString(m.FollowerID)
	w.PutUint64(m.AppliedLSN)
	w.PutBool(m.Abort)
	w.PutString(m.FollowerBootID)
	return w.Buf
}

// DecodeCatchupDoneReq decodes a CatchupDoneReqMsg.
func DecodeCatchupDoneReq(b []byte) (CatchupDoneReqMsg, error) {
	r := NewBinReader(b)
	var m CatchupDoneReqMsg
	var err error
	if m.ShardID, err = r.GetUint32(); err != nil {
		return m, err
	}
	if m.SessionID, err = r.GetUint64(); err != nil {
		return m, err
	}
	if m.FollowerID, err = r.GetString(); err != nil {
		return m, err
	}
	if m.AppliedLSN, err = r.GetUint64(); err != nil {
		return m, err
	}
	if m.Abort, err = r.GetBool(); err != nil {
		return m, err
	}
	if m.FollowerBootID, err = r.GetString(); err != nil {
		return m, err
	}
	if err := r.CheckDone(); err != nil {
		return m, err
	}
	return m, nil
}

// EncodeCatchupDoneResp encodes a CatchupDoneRespMsg.
func EncodeCatchupDoneResp(m CatchupDoneRespMsg) []byte {
	w := NewBinWriter(20 + len(m.ErrMsg))
	w.PutUint32(m.ShardID)
	w.PutUint64(m.SessionID)
	w.PutBool(m.OK)
	w.PutString(m.ErrMsg)
	return w.Buf
}

// DecodeCatchupDoneResp decodes a CatchupDoneRespMsg.
func DecodeCatchupDoneResp(b []byte) (CatchupDoneRespMsg, error) {
	r := NewBinReader(b)
	var m CatchupDoneRespMsg
	var err error
	if m.ShardID, err = r.GetUint32(); err != nil {
		return m, err
	}
	if m.SessionID, err = r.GetUint64(); err != nil {
		return m, err
	}
	if m.OK, err = r.GetBool(); err != nil {
		return m, err
	}
	if m.ErrMsg, err = r.GetString(); err != nil {
		return m, err
	}
	if err := r.CheckDone(); err != nil {
		return m, err
	}
	return m, nil
}

// EncodeTransferPrimaryReq encodes a TransferPrimaryReqMsg.
func EncodeTransferPrimaryReq(m TransferPrimaryReqMsg) []byte {
	w := NewBinWriter(16 + len(m.TargetNodeID))
	w.PutUint32(m.ShardID)
	w.PutUint64(m.ExpectedTerm)
	w.PutString(m.TargetNodeID)
	return w.Buf
}

// DecodeTransferPrimaryReq decodes a TransferPrimaryReqMsg.
func DecodeTransferPrimaryReq(b []byte) (TransferPrimaryReqMsg, error) {
	r := NewBinReader(b)
	var m TransferPrimaryReqMsg
	var err error
	if m.ShardID, err = r.GetUint32(); err != nil {
		return m, err
	}
	if m.ExpectedTerm, err = r.GetUint64(); err != nil {
		return m, err
	}
	if m.TargetNodeID, err = r.GetString(); err != nil {
		return m, err
	}
	if err := r.CheckDone(); err != nil {
		return m, err
	}
	return m, nil
}

// EncodeTransferPrimaryResp encodes a TransferPrimaryRespMsg.
func EncodeTransferPrimaryResp(m TransferPrimaryRespMsg) []byte {
	w := NewBinWriter(16 + len(m.Err.Msg) + len(m.Err.Data))
	w.PutUint32(m.ShardID)
	w.PutBool(m.OK)
	w.PutWireError(m.Err)
	return w.Buf
}

// DecodeTransferPrimaryResp decodes a TransferPrimaryRespMsg.
func DecodeTransferPrimaryResp(b []byte) (TransferPrimaryRespMsg, error) {
	r := NewBinReader(b)
	var m TransferPrimaryRespMsg
	var err error
	if m.ShardID, err = r.GetUint32(); err != nil {
		return m, err
	}
	if m.OK, err = r.GetBool(); err != nil {
		return m, err
	}
	if m.Err, err = r.GetWireError(); err != nil {
		return m, err
	}
	if err := r.CheckDone(); err != nil {
		return m, err
	}
	return m, nil
}

// EncodePrimaryShrinkReq encodes a PrimaryShrinkReqMsg.
func EncodePrimaryShrinkReq(m PrimaryShrinkReqMsg) []byte {
	w := NewBinWriter(24 + len(m.TargetNodeID))
	w.PutUint32(m.ShardID)
	w.PutUint64(m.ExpectedTerm)
	w.PutUint64(m.ExpectedEpoch)
	w.PutString(m.TargetNodeID)
	return w.Buf
}

// DecodePrimaryShrinkReq decodes a PrimaryShrinkReqMsg.
func DecodePrimaryShrinkReq(b []byte) (PrimaryShrinkReqMsg, error) {
	r := NewBinReader(b)
	var m PrimaryShrinkReqMsg
	var err error
	if m.ShardID, err = r.GetUint32(); err != nil {
		return m, err
	}
	if m.ExpectedTerm, err = r.GetUint64(); err != nil {
		return m, err
	}
	if m.ExpectedEpoch, err = r.GetUint64(); err != nil {
		return m, err
	}
	if m.TargetNodeID, err = r.GetString(); err != nil {
		return m, err
	}
	if err := r.CheckDone(); err != nil {
		return m, err
	}
	return m, nil
}

// EncodePrimaryShrinkResp encodes a PrimaryShrinkRespMsg.
func EncodePrimaryShrinkResp(m PrimaryShrinkRespMsg) []byte {
	w := NewBinWriter(16 + len(m.Err.Msg) + len(m.Err.Data))
	w.PutUint32(m.ShardID)
	w.PutBool(m.OK)
	w.PutWireError(m.Err)
	return w.Buf
}

// DecodePrimaryShrinkResp decodes a PrimaryShrinkRespMsg.
func DecodePrimaryShrinkResp(b []byte) (PrimaryShrinkRespMsg, error) {
	r := NewBinReader(b)
	var m PrimaryShrinkRespMsg
	var err error
	if m.ShardID, err = r.GetUint32(); err != nil {
		return m, err
	}
	if m.OK, err = r.GetBool(); err != nil {
		return m, err
	}
	if m.Err, err = r.GetWireError(); err != nil {
		return m, err
	}
	if err := r.CheckDone(); err != nil {
		return m, err
	}
	return m, nil
}

// EncodeLeaderTimeoutShrinkReq encodes a LeaderTimeoutShrinkReqMsg.
func EncodeLeaderTimeoutShrinkReq(m LeaderTimeoutShrinkReqMsg) []byte {
	w := NewBinWriter(32 + len(m.FollowerID) + len(m.ProposerNodeID) + len(m.ProposerBootID))
	w.PutUint32(m.ShardID)
	w.PutString(m.FollowerID)
	w.PutString(m.ProposerNodeID)
	w.PutString(m.ProposerBootID)
	w.PutUint64(m.ExpectedTerm)
	w.PutUint64(m.ExpectedEpoch)
	return w.Buf
}

// DecodeLeaderTimeoutShrinkReq decodes a LeaderTimeoutShrinkReqMsg.
func DecodeLeaderTimeoutShrinkReq(b []byte) (LeaderTimeoutShrinkReqMsg, error) {
	r := NewBinReader(b)
	var m LeaderTimeoutShrinkReqMsg
	var err error
	if m.ShardID, err = r.GetUint32(); err != nil {
		return m, err
	}
	if m.FollowerID, err = r.GetString(); err != nil {
		return m, err
	}
	if m.ProposerNodeID, err = r.GetString(); err != nil {
		return m, err
	}
	if m.ProposerBootID, err = r.GetString(); err != nil {
		return m, err
	}
	if m.ExpectedTerm, err = r.GetUint64(); err != nil {
		return m, err
	}
	if m.ExpectedEpoch, err = r.GetUint64(); err != nil {
		return m, err
	}
	if err := r.CheckDone(); err != nil {
		return m, err
	}
	return m, nil
}

// EncodeLeaderTimeoutShrinkResp encodes a LeaderTimeoutShrinkRespMsg.
func EncodeLeaderTimeoutShrinkResp(m LeaderTimeoutShrinkRespMsg) []byte {
	w := NewBinWriter(16 + len(m.Err.Msg) + len(m.Err.Data))
	w.PutUint32(m.ShardID)
	w.PutBool(m.OK)
	w.PutWireError(m.Err)
	return w.Buf
}

// DecodeLeaderTimeoutShrinkResp decodes a LeaderTimeoutShrinkRespMsg.
func DecodeLeaderTimeoutShrinkResp(b []byte) (LeaderTimeoutShrinkRespMsg, error) {
	r := NewBinReader(b)
	var m LeaderTimeoutShrinkRespMsg
	var err error
	if m.ShardID, err = r.GetUint32(); err != nil {
		return m, err
	}
	if m.OK, err = r.GetBool(); err != nil {
		return m, err
	}
	if m.Err, err = r.GetWireError(); err != nil {
		return m, err
	}
	if err := r.CheckDone(); err != nil {
		return m, err
	}
	return m, nil
}

// EncodeIdemTombstoneReq encodes an IdemTombstoneReqMsg.
func EncodeIdemTombstoneReq(m IdemTombstoneReqMsg) []byte {
	w := NewBinWriter(40 + len(m.AccountID) + len(m.IdemKey))
	w.PutUint32(m.ShardID)
	w.PutString(m.AccountID)
	w.PutString(m.IdemKey)
	w.PutInt64(m.OrigExpiresMS)
	w.Buf = append(w.Buf, m.RunID[:]...)
	return w.Buf
}

// DecodeIdemTombstoneReq decodes an IdemTombstoneReqMsg.
func DecodeIdemTombstoneReq(b []byte) (IdemTombstoneReqMsg, error) {
	r := NewBinReader(b)
	var m IdemTombstoneReqMsg
	var err error
	if m.ShardID, err = r.GetUint32(); err != nil {
		return m, err
	}
	if m.AccountID, err = r.GetString(); err != nil {
		return m, err
	}
	if m.IdemKey, err = r.GetString(); err != nil {
		return m, err
	}
	if m.OrigExpiresMS, err = r.GetInt64(); err != nil {
		return m, err
	}
	if r.Remaining() < 16 {
		return m, fmt.Errorf("%w: truncated runID in IdemTombstoneReq", ErrInvalidMessage)
	}
	copy(m.RunID[:], r.B[r.Off:r.Off+16])
	r.Off += 16
	if err := r.CheckDone(); err != nil {
		return m, err
	}
	return m, nil
}

// EncodeIdemTombstoneResp encodes an IdemTombstoneRespMsg.
func EncodeIdemTombstoneResp(m IdemTombstoneRespMsg) []byte {
	w := NewBinWriter(12 + len(m.ErrMsg))
	w.PutUint32(m.ShardID)
	w.PutBool(m.OK)
	w.PutString(m.ErrMsg)
	return w.Buf
}

// DecodeIdemTombstoneResp decodes an IdemTombstoneRespMsg.
func DecodeIdemTombstoneResp(b []byte) (IdemTombstoneRespMsg, error) {
	r := NewBinReader(b)
	var m IdemTombstoneRespMsg
	var err error
	if m.ShardID, err = r.GetUint32(); err != nil {
		return m, err
	}
	if m.OK, err = r.GetBool(); err != nil {
		return m, err
	}
	if m.ErrMsg, err = r.GetString(); err != nil {
		return m, err
	}
	if err := r.CheckDone(); err != nil {
		return m, err
	}
	return m, nil
}

// EncodeNotPrimaryError encodes a NotPrimaryError to compact binary form.
func EncodeNotPrimaryError(e NotPrimaryError) []byte {
	w := NewBinWriter(40 + len(e.PrimaryNode) + len(e.PrimaryAddr) + len(e.Reason))
	w.PutUint32(e.ShardID)
	w.PutString(e.PrimaryNode)
	w.PutString(e.PrimaryAddr)
	w.PutUint64(e.Epoch)
	w.PutUint64(e.Term)
	w.PutUint64(e.TableVersion)
	w.PutString(e.Reason)
	return w.Buf
}

// DecodeNotPrimaryError decodes a binary NotPrimaryError.
func DecodeNotPrimaryError(b []byte) (NotPrimaryError, error) {
	r := NewBinReader(b)
	var e NotPrimaryError
	var err error
	if e.ShardID, err = r.GetUint32(); err != nil {
		return e, err
	}
	if e.PrimaryNode, err = r.GetString(); err != nil {
		return e, err
	}
	if e.PrimaryAddr, err = r.GetString(); err != nil {
		return e, err
	}
	if e.Epoch, err = r.GetUint64(); err != nil {
		return e, err
	}
	if e.Term, err = r.GetUint64(); err != nil {
		return e, err
	}
	if e.TableVersion, err = r.GetUint64(); err != nil {
		return e, err
	}
	if e.Reason, err = r.GetString(); err != nil {
		return e, err
	}
	if err := r.CheckDone(); err != nil {
		return e, err
	}
	return e, nil
}

// EncodeWrongShardError encodes a WrongShardError to compact binary form.
func EncodeWrongShardError(e WrongShardError) []byte {
	w := NewBinWriter(24 + len(e.Reason))
	w.PutUint32(e.ShardID)
	w.PutUint32(e.ExpectedShardID)
	w.PutUint64(e.TableVersion)
	w.PutString(e.Reason)
	return w.Buf
}

// DecodeWrongShardError decodes a binary WrongShardError.
func DecodeWrongShardError(b []byte) (WrongShardError, error) {
	r := NewBinReader(b)
	var e WrongShardError
	var err error
	if e.ShardID, err = r.GetUint32(); err != nil {
		return e, err
	}
	if e.ExpectedShardID, err = r.GetUint32(); err != nil {
		return e, err
	}
	if e.TableVersion, err = r.GetUint64(); err != nil {
		return e, err
	}
	if e.Reason, err = r.GetString(); err != nil {
		return e, err
	}
	if err := r.CheckDone(); err != nil {
		return e, err
	}
	return e, nil
}

// EncodePartitionMovedError encodes a PartitionMovedError to compact binary form.
func EncodePartitionMovedError(e PartitionMovedError) []byte {
	w := NewBinWriter(24 + len(e.PrimaryAddr))
	w.PutUint64(uint64(e.PartitionID))
	w.PutUint32(e.OwnerGroupID)
	w.PutUint64(uint64(e.OwnershipEpoch))
	w.PutString(e.PrimaryAddr)
	return w.Buf
}

// DecodePartitionMovedError decodes a binary PartitionMovedError.
func DecodePartitionMovedError(b []byte) (PartitionMovedError, error) {
	r := NewBinReader(b)
	var e PartitionMovedError
	var err error
	pid, err := r.GetUint64()
	if err != nil {
		return e, err
	}
	e.PartitionID = partition.PartitionID(pid)
	if e.OwnerGroupID, err = r.GetUint32(); err != nil {
		return e, err
	}
	ep, err := r.GetUint64()
	if err != nil {
		return e, err
	}
	e.OwnershipEpoch = partition.OwnershipEpoch(ep)
	if e.PrimaryAddr, err = r.GetString(); err != nil {
		return e, err
	}
	if err := r.CheckDone(); err != nil {
		return e, err
	}
	return e, nil
}
