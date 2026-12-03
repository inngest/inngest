package cluster

import (
	"encoding/binary"
	"fmt"
	"math"
	"sync"

	"github.com/inngest/inngest/pkg/statestore/wal"
)

// Binary encoding helpers for compact, allocation-light wire codecs.

const maxPooledBinBufCap = 64 << 10

var binBufPool = sync.Pool{
	New: func() any {
		b := make([]byte, 0, 512)
		return &b
	},
}

func acquireBinBuf(capHint int) *[]byte {
	bp := binBufPool.Get().(*[]byte)
	if cap(*bp) < capHint {
		*bp = make([]byte, 0, capHint)
	} else {
		*bp = (*bp)[:0]
	}
	return bp
}

func releaseBinBuf(bp *[]byte) {
	if bp == nil {
		return
	}
	if cap(*bp) > maxPooledBinBufCap {
		return
	}
	*bp = (*bp)[:0]
	binBufPool.Put(bp)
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

func (r *binReader) checkDone() error {
	if r.off != len(r.b) {
		return fmt.Errorf("%w: %d trailing bytes", ErrInvalidMessage, len(r.b)-r.off)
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

// getBytesView returns a zero-copy subslice referencing the reader's backing
// buffer. Callers must only use the returned slice transiently (e.g., passing
// it directly to json.Unmarshal) and must never retain or mutate it.
func (r *binReader) getBytesView() ([]byte, error) {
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
	out := r.b[r.off : r.off+int(n)]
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
	hint := 72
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
	if r.remaining() > 0 {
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
	}
	if err := r.checkDone(); err != nil {
		return m, err
	}
	return m, nil
}

// EncodeReplAck encodes a ReplAckMsg to compact binary form.
func EncodeReplAck(m ReplAckMsg) []byte {
	hint := 72 + len(m.ErrMsg) + len(m.BootID)
	if m.NeedTruncate || len(m.Anchors) > 0 {
		hint += 5 + len(m.Anchors)*24
	}
	w := newBinWriter(hint)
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
	if m.BootID != "" || m.NeedTruncate || len(m.Anchors) > 0 {
		w.putString(m.BootID)
	}
	if m.NeedTruncate || len(m.Anchors) > 0 {
		w.putBool(m.NeedTruncate)
		w.putUint32(uint32(len(m.Anchors)))
		for _, a := range m.Anchors {
			w.putUint64(a.LSN)
			w.putUint64(a.Term)
			w.putUint64(a.PrefixHash)
		}
	}
	return w.buf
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
	if r.remaining() > 0 {
		if m.BootID, err = r.getString(); err != nil {
			return m, err
		}
	}
	if r.remaining() > 0 {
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
	}
	if err := r.checkDone(); err != nil {
		return m, err
	}
	return m, nil
}

// EncodeCatchupStartReq encodes a CatchupStartReqMsg.
func EncodeCatchupStartReq(m CatchupStartReqMsg) []byte {
	w := newBinWriter(65 + len(m.FollowerID) + len(m.FollowerAddr))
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
	if r.remaining() > 0 {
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
	}
	if err := r.checkDone(); err != nil {
		return m, err
	}
	return m, nil
}

// EncodeCatchupStartResp encodes a CatchupStartRespMsg.
func EncodeCatchupStartResp(m CatchupStartRespMsg) []byte {
	hint := 72 + len(m.IdemSnapshot) + len(m.ErrMsg)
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
	w.putUint32(uint32(len(m.ColdBlocks)))
	for _, blk := range m.ColdBlocks {
		w.putUint32(blk.BlockID)
		w.putString(blk.Filename)
		w.putInt64(blk.Size)
		w.putBool(blk.IsJumbo)
		w.putUint32(blk.BlockEpoch)
	}
	w.putUint32(uint32(len(m.AuxSegments)))
	for _, seg := range m.AuxSegments {
		w.putString(seg.Filename)
		w.putInt64(seg.Size)
		w.putString(seg.Kind)
		w.putUint64(seg.SegID)
	}
	w.putBytes(m.IdemSnapshot)
	w.putString(m.ErrMsg)
	w.putBool(m.DeltaMode)
	w.putUint32(uint32(len(m.DeltaRecords)))
	for i := range m.DeltaRecords {
		w.putWALRecord(m.DeltaRecords[i])
	}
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
	numBlocks, err := r.getUint32()
	if err != nil {
		return m, err
	}
	if uint64(numBlocks) > uint64(r.remaining()/21+1) {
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
			if blk.IsJumbo, err = r.getBool(); err != nil {
				return m, err
			}
			if blk.BlockEpoch, err = r.getUint32(); err != nil {
				return m, err
			}
			m.ColdBlocks[i] = blk
		}
	}
	numAux, err := r.getUint32()
	if err != nil {
		return m, err
	}
	if uint64(numAux) > uint64(r.remaining()/24+1) {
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
			if seg.Kind, err = r.getString(); err != nil {
				return m, err
			}
			if seg.SegID, err = r.getUint64(); err != nil {
				return m, err
			}
			m.AuxSegments[i] = seg
		}
	}
	if m.IdemSnapshot, err = r.getBytes(); err != nil {
		return m, err
	}
	if m.ErrMsg, err = r.getString(); err != nil {
		return m, err
	}
	if r.remaining() > 0 {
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
	}
	if err := r.checkDone(); err != nil {
		return m, err
	}
	return m, nil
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
	// a binary older than table protocol 2 refuses trailing bytes, so a zero
	// LeaderCommittedLSN is left out.  the decoder reads a missing field as 0.
	if m.LeaderCommittedLSN != 0 {
		w.putUint64(m.LeaderCommittedLSN)
	}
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
	if r.remaining() > 0 {
		if m.LeaderCommittedLSN, err = r.getUint64(); err != nil {
			return m, err
		}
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
	if m.FollowerBootID != "" {
		w.putString(m.FollowerBootID)
	}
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
	if r.remaining() > 0 {
		if m.FollowerBootID, err = r.getString(); err != nil {
			return m, err
		}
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

// EncodeTransferPrepareReq encodes a TransferPrepareReqMsg.
func EncodeTransferPrepareReq(m TransferPrepareReqMsg) []byte {
	w := newBinWriter(29 + len(m.TargetNodeID))
	w.putUint32(m.ShardID)
	w.putUint64(m.Epoch)
	w.putUint64(m.ExpectedTerm)
	w.putString(m.TargetNodeID)
	if m.Abort {
		w.putBool(true)
	}
	return w.buf
}

// DecodeTransferPrepareReq decodes a TransferPrepareReqMsg.
func DecodeTransferPrepareReq(b []byte) (TransferPrepareReqMsg, error) {
	r := newBinReader(b)
	var m TransferPrepareReqMsg
	var err error
	if m.ShardID, err = r.getUint32(); err != nil {
		return m, err
	}
	if m.Epoch, err = r.getUint64(); err != nil {
		return m, err
	}
	if m.ExpectedTerm, err = r.getUint64(); err != nil {
		return m, err
	}
	if m.TargetNodeID, err = r.getString(); err != nil {
		return m, err
	}
	if r.remaining() > 0 {
		if m.Abort, err = r.getBool(); err != nil {
			return m, err
		}
	}
	if err := r.checkDone(); err != nil {
		return m, err
	}
	return m, nil
}

// EncodeTransferPrepareResp encodes a TransferPrepareRespMsg.
func EncodeTransferPrepareResp(m TransferPrepareRespMsg) []byte {
	w := newBinWriter(48 + len(m.ErrMsg) + len(m.BootID))
	w.putUint32(m.ShardID)
	w.putBool(m.OK)
	w.putUint64(m.Term)
	w.putUint64(m.CommittedLSN)
	w.putUint64(m.PrefixHash)
	w.putString(m.ErrMsg)
	if m.BootID != "" || m.Epoch != 0 {
		w.putString(m.BootID)
		w.putUint64(m.Epoch)
	}
	return w.buf
}

// DecodeTransferPrepareResp decodes a TransferPrepareRespMsg.
func DecodeTransferPrepareResp(b []byte) (TransferPrepareRespMsg, error) {
	r := newBinReader(b)
	var m TransferPrepareRespMsg
	var err error
	if m.ShardID, err = r.getUint32(); err != nil {
		return m, err
	}
	if m.OK, err = r.getBool(); err != nil {
		return m, err
	}
	if m.Term, err = r.getUint64(); err != nil {
		return m, err
	}
	if m.CommittedLSN, err = r.getUint64(); err != nil {
		return m, err
	}
	if m.PrefixHash, err = r.getUint64(); err != nil {
		return m, err
	}
	if m.ErrMsg, err = r.getString(); err != nil {
		return m, err
	}
	if r.remaining() > 0 {
		if m.BootID, err = r.getString(); err != nil {
			return m, err
		}
		if m.Epoch, err = r.getUint64(); err != nil {
			return m, err
		}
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
	if r.remaining() > 0 {
		if r.remaining() < 16 {
			return m, fmt.Errorf("%w: truncated runID in IdemTombstoneReq", ErrInvalidMessage)
		}
		copy(m.RunID[:], r.b[r.off:r.off+16])
		r.off += 16
	}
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
