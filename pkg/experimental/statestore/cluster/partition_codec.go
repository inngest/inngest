package cluster

import (
	"fmt"
	"math"

	"github.com/inngest/inngest/pkg/experimental/statestore/partition"
)

// Explicit decode bounds for partition migration wire messages so corrupt
// length prefixes fail fast with ErrInvalidMessage instead of triggering OOM.
const (
	MaxPartSnapEntries      uint32 = 1 << 20  // 1,048,576 entries per chunk
	MaxPartTailBatches      uint32 = 1 << 20  // 1,048,576 batches per RPC
	MaxPartBytesField       uint32 = 64 << 20 // 64 MiB max single key/value/payload
	MaxPartCursorBytes      uint32 = 1 << 20  // 1 MiB max opaque cursor
	MaxPartWireErrMsgBytes  uint32 = 64 << 10 // 64 KiB max error message
	MaxPartWireErrDataBytes uint32 = 64 << 10 // 64 KiB max error detail payload
)

func getStrictBool(r *binReader) (bool, error) {
	v, err := r.getUint8()
	if err != nil {
		return false, err
	}
	if v > 1 {
		return false, fmt.Errorf("%w: invalid bool byte %d", ErrInvalidMessage, v)
	}
	return v == 1, nil
}

func getBoundedBytes(r *binReader, maxLen uint32, field string) ([]byte, error) {
	n, err := r.getUint32()
	if err != nil {
		return nil, err
	}
	if n > maxLen {
		return nil, fmt.Errorf("%w: %s length %d exceeds max %d", ErrInvalidMessage, field, n, maxLen)
	}
	if uint64(n) > uint64(r.remaining()) {
		return nil, fmt.Errorf("%w: truncated %s len=%d rem=%d", ErrInvalidMessage, field, n, r.remaining())
	}
	if n == 0 {
		return nil, nil
	}
	out := make([]byte, n)
	copy(out, r.b[r.off:r.off+int(n)])
	r.off += int(n)
	return out, nil
}

func getBoundedString(r *binReader, maxLen uint32, field string) (string, error) {
	n, err := r.getUint32()
	if err != nil {
		return "", err
	}
	if n > maxLen {
		return "", fmt.Errorf("%w: %s length %d exceeds max %d", ErrInvalidMessage, field, n, maxLen)
	}
	if uint64(n) > uint64(r.remaining()) {
		return "", fmt.Errorf("%w: truncated %s len=%d rem=%d", ErrInvalidMessage, field, n, r.remaining())
	}
	if n == 0 {
		return "", nil
	}
	s := string(r.b[r.off : r.off+int(n)])
	r.off += int(n)
	return s, nil
}

func putBoundedBytes(w *binWriter, b []byte, maxLen uint32, field string) {
	if uint64(len(b)) > uint64(maxLen) {
		panic(fmt.Sprintf("cluster: partition codec: %s length %d exceeds max %d", field, len(b), maxLen))
	}
	w.putBytes(b)
}

func clampWireErrMsg(msg string) string {
	if uint64(len(msg)) > uint64(MaxPartWireErrMsgBytes) {
		return msg[:MaxPartWireErrMsgBytes]
	}
	return msg
}

func putPartWireError(w *binWriter, pe PartWireError) {
	if pe.Code == PartErrWire && pe.Wire.Code == WireErrNone {
		// Never emit an undecodable PartErrWire(WireErrNone) frame.
		pe = PartWireError{
			Code: PartErrGeneric,
			Msg:  "cluster: malformed remote partition wire error",
		}
	}
	w.putUint16(uint16(pe.Code))
	switch pe.Code {
	case PartErrNone:
		return
	case PartErrWire:
		we := pe.Wire
		we.Msg = clampWireErrMsg(we.Msg)
		if uint64(len(we.Data)) > uint64(MaxPartWireErrDataBytes) {
			panic(fmt.Sprintf("cluster: partition codec: wire_err.data length %d exceeds max %d", len(we.Data), MaxPartWireErrDataBytes))
		}
		w.putWireError(we)
	default:
		w.putString(clampWireErrMsg(pe.Msg))
	}
}

func getPartWireError(r *binReader) (PartWireError, error) {
	codeRaw, err := r.getUint16()
	if err != nil {
		return PartWireError{}, err
	}
	code := PartErrorCode(codeRaw)
	switch code {
	case PartErrNone:
		return PartWireError{Code: PartErrNone}, nil
	case PartErrWire:
		wCodeRaw, err := r.getUint16()
		if err != nil {
			return PartWireError{}, err
		}
		wCode := WireErrorCode(wCodeRaw)
		if wCode == WireErrNone {
			return PartWireError{}, fmt.Errorf("%w: PartErrWire with WireErrNone", ErrInvalidMessage)
		}
		msg, err := getBoundedString(r, MaxPartWireErrMsgBytes, "wire_err.msg")
		if err != nil {
			return PartWireError{}, err
		}
		data, err := getBoundedBytes(r, MaxPartWireErrDataBytes, "wire_err.data")
		if err != nil {
			return PartWireError{}, err
		}
		return PartWireError{
			Code: PartErrWire,
			Wire: WireError{
				Code: wCode,
				Msg:  msg,
				Data: data,
			},
		}, nil
	default:
		msg, err := getBoundedString(r, MaxPartWireErrMsgBytes, "part_err.msg")
		if err != nil {
			return PartWireError{}, err
		}
		return PartWireError{Code: code, Msg: msg}, nil
	}
}

func partWireErrorSizeHint(pe PartWireError) int {
	switch pe.Code {
	case PartErrNone:
		return 2
	case PartErrWire:
		return 12 + len(pe.Wire.Msg) + len(pe.Wire.Data)
	default:
		return 6 + len(pe.Msg)
	}
}

func putPartSnapEntries(w *binWriter, entries []PartSnapEntry) {
	if uint64(len(entries)) > uint64(MaxPartSnapEntries) {
		panic(fmt.Sprintf("cluster: partition codec: snap entry count %d exceeds max %d", len(entries), MaxPartSnapEntries))
	}
	w.putUint32(uint32(len(entries)))
	for i := range entries {
		putBoundedBytes(w, entries[i].Key, MaxPartBytesField, "snap_entry.key")
		putBoundedBytes(w, entries[i].Value, MaxPartBytesField, "snap_entry.value")
	}
}

func getPartSnapEntries(r *binReader) ([]PartSnapEntry, error) {
	n, err := r.getUint32()
	if err != nil {
		return nil, err
	}
	if n == 0 {
		return nil, nil
	}
	// Each entry encodes at minimum two uint32 length headers (8 bytes).
	if n > MaxPartSnapEntries || uint64(n) > uint64(r.remaining()/8) || n > math.MaxInt32 {
		return nil, fmt.Errorf("%w: implausible snapshot entry count %d", ErrInvalidMessage, n)
	}
	out := make([]PartSnapEntry, n)
	for i := range n {
		k, err := getBoundedBytes(r, MaxPartBytesField, "snap_entry.key")
		if err != nil {
			return nil, err
		}
		v, err := getBoundedBytes(r, MaxPartBytesField, "snap_entry.value")
		if err != nil {
			return nil, err
		}
		out[i] = PartSnapEntry{Key: k, Value: v}
	}
	return out, nil
}

func putPartTailBatches(w *binWriter, batches []PartTailBatch) {
	if uint64(len(batches)) > uint64(MaxPartTailBatches) {
		panic(fmt.Sprintf("cluster: partition codec: tail batch count %d exceeds max %d", len(batches), MaxPartTailBatches))
	}
	w.putUint32(uint32(len(batches)))
	for i := range batches {
		w.putUint64(uint64(batches[i].FirstSeq))
		w.putUint32(batches[i].BatchCount)
		putBoundedBytes(w, batches[i].Payload, MaxPartBytesField, "tail_batch.payload")
	}
}

func getPartTailBatches(r *binReader) ([]PartTailBatch, error) {
	n, err := r.getUint32()
	if err != nil {
		return nil, err
	}
	if n == 0 {
		return nil, nil
	}
	// Each batch encodes at minimum FirstSeq(8) + BatchCount(4) + PayloadLen(4) = 16 bytes.
	if n > MaxPartTailBatches || uint64(n) > uint64(r.remaining()/16) || n > math.MaxInt32 {
		return nil, fmt.Errorf("%w: implausible tail batch count %d", ErrInvalidMessage, n)
	}
	out := make([]PartTailBatch, n)
	for i := range n {
		firstSeq, err := r.getUint64()
		if err != nil {
			return nil, err
		}
		batchCount, err := r.getUint32()
		if err != nil {
			return nil, err
		}
		payload, err := getBoundedBytes(r, MaxPartBytesField, "tail_batch.payload")
		if err != nil {
			return nil, err
		}
		out[i] = PartTailBatch{
			FirstSeq:   partition.PartitionSeq(firstSeq),
			BatchCount: batchCount,
			Payload:    payload,
		}
	}
	return out, nil
}

// --- 192 / 193: PartSnapReadReq / PartSnapReadResp ---

// EncodePartSnapReadReq encodes m into compact binary wire form.
// CloseOnly is encoded as a single trailing 0x01 byte only when true so
// CloseOnly == false remains byte-for-byte compatible with legacy frames.
func EncodePartSnapReadReq(m PartSnapReadReq) []byte {
	size := 36 + len(m.Cursor)
	if m.CloseOnly {
		size++
	}
	w := newBinWriter(size)
	w.putUint32(m.GroupID)
	w.putUint64(uint64(m.PartitionID))
	w.putUint64(uint64(m.OwnershipEpoch))
	w.putUint64(m.SnapID)
	putBoundedBytes(&w, m.Cursor, MaxPartCursorBytes, "snap_read.cursor")
	w.putUint32(m.MaxBytes)
	if m.CloseOnly {
		w.putUint8(1)
	}
	return w.buf
}

// DecodePartSnapReadReq decodes a binary PartSnapReadReq.
func DecodePartSnapReadReq(b []byte) (PartSnapReadReq, error) {
	r := newBinReader(b)
	var m PartSnapReadReq
	var err error
	if m.GroupID, err = r.getUint32(); err != nil {
		return m, err
	}
	pid, err := r.getUint64()
	if err != nil {
		return m, err
	}
	m.PartitionID = partition.PartitionID(pid)
	ep, err := r.getUint64()
	if err != nil {
		return m, err
	}
	m.OwnershipEpoch = partition.OwnershipEpoch(ep)
	if m.SnapID, err = r.getUint64(); err != nil {
		return m, err
	}
	if m.Cursor, err = getBoundedBytes(&r, MaxPartCursorBytes, "snap_read.cursor"); err != nil {
		return m, err
	}
	if m.MaxBytes, err = r.getUint32(); err != nil {
		return m, err
	}
	if r.remaining() > 0 {
		flag, err := r.getUint8()
		if err != nil {
			return m, err
		}
		if flag != 1 {
			return m, fmt.Errorf("%w: invalid snap_read close_only flag %d", ErrInvalidMessage, flag)
		}
		m.CloseOnly = true
	}
	if err := r.checkExact(); err != nil {
		return m, err
	}
	return m, nil
}

// EncodePartSnapReadResp encodes m into compact binary wire form.
func EncodePartSnapReadResp(m PartSnapReadResp) []byte {
	hint := 33 + len(m.NextCursor) + partWireErrorSizeHint(m.Err)
	for i := range m.Entries {
		hint += 8 + len(m.Entries[i].Key) + len(m.Entries[i].Value)
	}
	w := newBinWriter(hint)
	w.putUint64(m.SnapID)
	w.putUint64(uint64(m.SnapSeq))
	w.putUint64(uint64(m.OwnershipEpoch))
	putPartSnapEntries(&w, m.Entries)
	putBoundedBytes(&w, m.NextCursor, MaxPartCursorBytes, "snap_read.next_cursor")
	w.putBool(m.Done)
	putPartWireError(&w, m.Err)
	return w.buf
}

// DecodePartSnapReadResp decodes a binary PartSnapReadResp.
func DecodePartSnapReadResp(b []byte) (PartSnapReadResp, error) {
	r := newBinReader(b)
	var m PartSnapReadResp
	var err error
	if m.SnapID, err = r.getUint64(); err != nil {
		return m, err
	}
	seq, err := r.getUint64()
	if err != nil {
		return m, err
	}
	m.SnapSeq = partition.PartitionSeq(seq)
	ep, err := r.getUint64()
	if err != nil {
		return m, err
	}
	m.OwnershipEpoch = partition.OwnershipEpoch(ep)
	if m.Entries, err = getPartSnapEntries(&r); err != nil {
		return m, err
	}
	if m.NextCursor, err = getBoundedBytes(&r, MaxPartCursorBytes, "snap_read.next_cursor"); err != nil {
		return m, err
	}
	if m.Done, err = getStrictBool(&r); err != nil {
		return m, err
	}
	if m.Err, err = getPartWireError(&r); err != nil {
		return m, err
	}
	if err := r.checkExact(); err != nil {
		return m, err
	}
	return m, nil
}

// --- 194 / 195: PartSnapInstallReq / PartSnapInstallResp ---

// EncodePartSnapInstallReq encodes m into compact binary wire form.
func EncodePartSnapInstallReq(m PartSnapInstallReq) []byte {
	hint := 57
	for i := range m.Entries {
		hint += 8 + len(m.Entries[i].Key) + len(m.Entries[i].Value)
	}
	w := newBinWriter(hint)
	w.putUint32(m.GroupID)
	w.putUint64(uint64(m.PartitionID))
	w.putUint64(uint64(m.ExpectedEpoch))
	w.putUint64(m.SnapID)
	w.putUint64(uint64(m.SnapSeq))
	putPartSnapEntries(&w, m.Entries)
	w.putBool(m.Final)
	w.putUint64(m.TargetGen)
	w.putUint64(m.ChunkIndex)
	return w.buf
}

// DecodePartSnapInstallReq decodes a binary PartSnapInstallReq.
func DecodePartSnapInstallReq(b []byte) (PartSnapInstallReq, error) {
	r := newBinReader(b)
	var m PartSnapInstallReq
	var err error
	if m.GroupID, err = r.getUint32(); err != nil {
		return m, err
	}
	pid, err := r.getUint64()
	if err != nil {
		return m, err
	}
	m.PartitionID = partition.PartitionID(pid)
	ep, err := r.getUint64()
	if err != nil {
		return m, err
	}
	m.ExpectedEpoch = partition.OwnershipEpoch(ep)
	if m.SnapID, err = r.getUint64(); err != nil {
		return m, err
	}
	seq, err := r.getUint64()
	if err != nil {
		return m, err
	}
	m.SnapSeq = partition.PartitionSeq(seq)
	if m.Entries, err = getPartSnapEntries(&r); err != nil {
		return m, err
	}
	if m.Final, err = getStrictBool(&r); err != nil {
		return m, err
	}
	if m.TargetGen, err = r.getUint64(); err != nil {
		return m, err
	}
	if m.ChunkIndex, err = r.getUint64(); err != nil {
		return m, err
	}
	if err := r.checkExact(); err != nil {
		return m, err
	}
	return m, nil
}

// EncodePartSnapInstallResp encodes m into compact binary wire form.
func EncodePartSnapInstallResp(m PartSnapInstallResp) []byte {
	w := newBinWriter(9 + partWireErrorSizeHint(m.Err))
	w.putUint64(uint64(m.DurableSeq))
	w.putBool(m.SnapInstalled)
	putPartWireError(&w, m.Err)
	return w.buf
}

// DecodePartSnapInstallResp decodes a binary PartSnapInstallResp.
func DecodePartSnapInstallResp(b []byte) (PartSnapInstallResp, error) {
	r := newBinReader(b)
	var m PartSnapInstallResp
	var err error
	seq, err := r.getUint64()
	if err != nil {
		return m, err
	}
	m.DurableSeq = partition.PartitionSeq(seq)
	if m.SnapInstalled, err = getStrictBool(&r); err != nil {
		return m, err
	}
	if m.Err, err = getPartWireError(&r); err != nil {
		return m, err
	}
	if err := r.checkExact(); err != nil {
		return m, err
	}
	return m, nil
}

// --- 196 / 197: PartTailFetchReq / PartTailFetchResp ---

// EncodePartTailFetchReq encodes m into compact binary wire form.
func EncodePartTailFetchReq(m PartTailFetchReq) []byte {
	w := newBinWriter(32)
	w.putUint32(m.GroupID)
	w.putUint64(uint64(m.PartitionID))
	w.putUint64(uint64(m.OwnershipEpoch))
	w.putUint64(uint64(m.AfterSeq))
	w.putUint32(m.MaxBytes)
	return w.buf
}

// DecodePartTailFetchReq decodes a binary PartTailFetchReq.
func DecodePartTailFetchReq(b []byte) (PartTailFetchReq, error) {
	r := newBinReader(b)
	var m PartTailFetchReq
	var err error
	if m.GroupID, err = r.getUint32(); err != nil {
		return m, err
	}
	pid, err := r.getUint64()
	if err != nil {
		return m, err
	}
	m.PartitionID = partition.PartitionID(pid)
	ep, err := r.getUint64()
	if err != nil {
		return m, err
	}
	m.OwnershipEpoch = partition.OwnershipEpoch(ep)
	afterSeq, err := r.getUint64()
	if err != nil {
		return m, err
	}
	m.AfterSeq = partition.PartitionSeq(afterSeq)
	if m.MaxBytes, err = r.getUint32(); err != nil {
		return m, err
	}
	if err := r.checkExact(); err != nil {
		return m, err
	}
	return m, nil
}

// EncodePartTailFetchResp encodes m into compact binary wire form.
func EncodePartTailFetchResp(m PartTailFetchResp) []byte {
	hint := 21 + partWireErrorSizeHint(m.Err)
	for i := range m.Batches {
		hint += 16 + len(m.Batches[i].Payload)
	}
	w := newBinWriter(hint)
	putPartTailBatches(&w, m.Batches)
	w.putUint64(uint64(m.CommittedSeq))
	w.putBool(m.Frozen)
	w.putUint64(uint64(m.FrozenAtSeq))
	putPartWireError(&w, m.Err)
	return w.buf
}

// DecodePartTailFetchResp decodes a binary PartTailFetchResp.
func DecodePartTailFetchResp(b []byte) (PartTailFetchResp, error) {
	r := newBinReader(b)
	var m PartTailFetchResp
	var err error
	if m.Batches, err = getPartTailBatches(&r); err != nil {
		return m, err
	}
	cseq, err := r.getUint64()
	if err != nil {
		return m, err
	}
	m.CommittedSeq = partition.PartitionSeq(cseq)
	if m.Frozen, err = getStrictBool(&r); err != nil {
		return m, err
	}
	fseq, err := r.getUint64()
	if err != nil {
		return m, err
	}
	m.FrozenAtSeq = partition.PartitionSeq(fseq)
	if m.Err, err = getPartWireError(&r); err != nil {
		return m, err
	}
	if err := r.checkExact(); err != nil {
		return m, err
	}
	return m, nil
}

// --- 198 / 199: PartTailInstallReq / PartTailInstallResp ---

// EncodePartTailInstallReq encodes m into compact binary wire form.
func EncodePartTailInstallReq(m PartTailInstallReq) []byte {
	hint := 32
	for i := range m.Batches {
		hint += 16 + len(m.Batches[i].Payload)
	}
	w := newBinWriter(hint)
	w.putUint32(m.GroupID)
	w.putUint64(uint64(m.PartitionID))
	w.putUint64(uint64(m.ExpectedEpoch))
	putPartTailBatches(&w, m.Batches)
	w.putUint64(m.TargetGen)
	return w.buf
}

// DecodePartTailInstallReq decodes a binary PartTailInstallReq.
func DecodePartTailInstallReq(b []byte) (PartTailInstallReq, error) {
	r := newBinReader(b)
	var m PartTailInstallReq
	var err error
	if m.GroupID, err = r.getUint32(); err != nil {
		return m, err
	}
	pid, err := r.getUint64()
	if err != nil {
		return m, err
	}
	m.PartitionID = partition.PartitionID(pid)
	ep, err := r.getUint64()
	if err != nil {
		return m, err
	}
	m.ExpectedEpoch = partition.OwnershipEpoch(ep)
	if m.Batches, err = getPartTailBatches(&r); err != nil {
		return m, err
	}
	if m.TargetGen, err = r.getUint64(); err != nil {
		return m, err
	}
	if err := r.checkExact(); err != nil {
		return m, err
	}
	return m, nil
}

// EncodePartTailInstallResp encodes m into compact binary wire form.
func EncodePartTailInstallResp(m PartTailInstallResp) []byte {
	w := newBinWriter(8 + partWireErrorSizeHint(m.Err))
	w.putUint64(uint64(m.DurableSeq))
	putPartWireError(&w, m.Err)
	return w.buf
}

// DecodePartTailInstallResp decodes a binary PartTailInstallResp.
func DecodePartTailInstallResp(b []byte) (PartTailInstallResp, error) {
	r := newBinReader(b)
	var m PartTailInstallResp
	var err error
	seq, err := r.getUint64()
	if err != nil {
		return m, err
	}
	m.DurableSeq = partition.PartitionSeq(seq)
	if m.Err, err = getPartWireError(&r); err != nil {
		return m, err
	}
	if err := r.checkExact(); err != nil {
		return m, err
	}
	return m, nil
}

// --- 200 / 201: PartFreezeReq / PartFreezeResp ---

// EncodePartFreezeReq encodes m into compact binary wire form.
func EncodePartFreezeReq(m PartFreezeReq) []byte {
	w := newBinWriter(20)
	w.putUint32(m.GroupID)
	w.putUint64(uint64(m.PartitionID))
	w.putUint64(uint64(m.ExpectedEpoch))
	return w.buf
}

// DecodePartFreezeReq decodes a binary PartFreezeReq.
func DecodePartFreezeReq(b []byte) (PartFreezeReq, error) {
	r := newBinReader(b)
	var m PartFreezeReq
	var err error
	if m.GroupID, err = r.getUint32(); err != nil {
		return m, err
	}
	pid, err := r.getUint64()
	if err != nil {
		return m, err
	}
	m.PartitionID = partition.PartitionID(pid)
	ep, err := r.getUint64()
	if err != nil {
		return m, err
	}
	m.ExpectedEpoch = partition.OwnershipEpoch(ep)
	if err := r.checkExact(); err != nil {
		return m, err
	}
	return m, nil
}

// EncodePartFreezeResp encodes m into compact binary wire form.
func EncodePartFreezeResp(m PartFreezeResp) []byte {
	w := newBinWriter(9 + partWireErrorSizeHint(m.Err))
	w.putUint64(uint64(m.FrozenAtSeq))
	w.putBool(m.Committed)
	putPartWireError(&w, m.Err)
	return w.buf
}

// DecodePartFreezeResp decodes a binary PartFreezeResp.
func DecodePartFreezeResp(b []byte) (PartFreezeResp, error) {
	r := newBinReader(b)
	var m PartFreezeResp
	var err error
	seq, err := r.getUint64()
	if err != nil {
		return m, err
	}
	m.FrozenAtSeq = partition.PartitionSeq(seq)
	if m.Committed, err = getStrictBool(&r); err != nil {
		return m, err
	}
	if m.Err, err = getPartWireError(&r); err != nil {
		return m, err
	}
	if err := r.checkExact(); err != nil {
		return m, err
	}
	return m, nil
}

// --- 202 / 203: PartStatusReq / PartStatusResp ---

// EncodePartStatusReq encodes m into compact binary wire form.
func EncodePartStatusReq(m PartStatusReq) []byte {
	w := newBinWriter(12)
	w.putUint32(m.GroupID)
	w.putUint64(uint64(m.PartitionID))
	return w.buf
}

// DecodePartStatusReq decodes a binary PartStatusReq.
func DecodePartStatusReq(b []byte) (PartStatusReq, error) {
	r := newBinReader(b)
	var m PartStatusReq
	var err error
	if m.GroupID, err = r.getUint32(); err != nil {
		return m, err
	}
	pid, err := r.getUint64()
	if err != nil {
		return m, err
	}
	m.PartitionID = partition.PartitionID(pid)
	if err := r.checkExact(); err != nil {
		return m, err
	}
	return m, nil
}

// EncodePartStatusResp encodes m into compact binary wire form.
func EncodePartStatusResp(m PartStatusResp) []byte {
	w := newBinWriter(36 + partWireErrorSizeHint(m.Err))
	w.putUint64(uint64(m.LocalEpoch))
	w.putBool(m.Active)
	w.putBool(m.Frozen)
	w.putUint64(uint64(m.FrozenAtSeq))
	w.putBool(m.Reclaimed)
	w.putBool(m.SnapInstalled)
	w.putUint64(uint64(m.SnapEpoch))
	w.putUint64(uint64(m.DurableSeq))
	putPartWireError(&w, m.Err)
	return w.buf
}

// DecodePartStatusResp decodes a binary PartStatusResp.
func DecodePartStatusResp(b []byte) (PartStatusResp, error) {
	r := newBinReader(b)
	var m PartStatusResp
	var err error
	ep, err := r.getUint64()
	if err != nil {
		return m, err
	}
	m.LocalEpoch = partition.OwnershipEpoch(ep)
	if m.Active, err = getStrictBool(&r); err != nil {
		return m, err
	}
	if m.Frozen, err = getStrictBool(&r); err != nil {
		return m, err
	}
	fseq, err := r.getUint64()
	if err != nil {
		return m, err
	}
	m.FrozenAtSeq = partition.PartitionSeq(fseq)
	if m.Reclaimed, err = getStrictBool(&r); err != nil {
		return m, err
	}
	if m.SnapInstalled, err = getStrictBool(&r); err != nil {
		return m, err
	}
	snapEp, err := r.getUint64()
	if err != nil {
		return m, err
	}
	m.SnapEpoch = partition.OwnershipEpoch(snapEp)
	dseq, err := r.getUint64()
	if err != nil {
		return m, err
	}
	m.DurableSeq = partition.PartitionSeq(dseq)
	if m.Err, err = getPartWireError(&r); err != nil {
		return m, err
	}
	if err := r.checkExact(); err != nil {
		return m, err
	}
	return m, nil
}

// --- 204 / 205: PartActivateReq / PartActivateResp ---

// EncodePartActivateReq encodes m into compact binary wire form.
func EncodePartActivateReq(m PartActivateReq) []byte {
	w := newBinWriter(36)
	w.putUint32(m.GroupID)
	w.putUint64(uint64(m.PartitionID))
	w.putUint64(uint64(m.Epoch))
	w.putUint64(uint64(m.ExpectedSeq))
	w.putUint64(m.TargetGen)
	return w.buf
}

// DecodePartActivateReq decodes a binary PartActivateReq.
func DecodePartActivateReq(b []byte) (PartActivateReq, error) {
	r := newBinReader(b)
	var m PartActivateReq
	var err error
	if m.GroupID, err = r.getUint32(); err != nil {
		return m, err
	}
	pid, err := r.getUint64()
	if err != nil {
		return m, err
	}
	m.PartitionID = partition.PartitionID(pid)
	ep, err := r.getUint64()
	if err != nil {
		return m, err
	}
	m.Epoch = partition.OwnershipEpoch(ep)
	seq, err := r.getUint64()
	if err != nil {
		return m, err
	}
	m.ExpectedSeq = partition.PartitionSeq(seq)
	if m.TargetGen, err = r.getUint64(); err != nil {
		return m, err
	}
	if err := r.checkExact(); err != nil {
		return m, err
	}
	return m, nil
}

// EncodePartActivateResp encodes m into compact binary wire form.
func EncodePartActivateResp(m PartActivateResp) []byte {
	w := newBinWriter(1 + partWireErrorSizeHint(m.Err))
	w.putBool(m.Activated)
	putPartWireError(&w, m.Err)
	return w.buf
}

// DecodePartActivateResp decodes a binary PartActivateResp.
func DecodePartActivateResp(b []byte) (PartActivateResp, error) {
	r := newBinReader(b)
	var m PartActivateResp
	var err error
	if m.Activated, err = getStrictBool(&r); err != nil {
		return m, err
	}
	if m.Err, err = getPartWireError(&r); err != nil {
		return m, err
	}
	if err := r.checkExact(); err != nil {
		return m, err
	}
	return m, nil
}

// --- 206 / 207: PartUnfreezeReq / PartUnfreezeResp ---

// EncodePartUnfreezeReq encodes m into compact binary wire form.
func EncodePartUnfreezeReq(m PartUnfreezeReq) []byte {
	w := newBinWriter(28)
	w.putUint32(m.GroupID)
	w.putUint64(uint64(m.PartitionID))
	w.putUint64(uint64(m.ExpectedEpoch))
	w.putUint64(uint64(m.NewEpoch))
	return w.buf
}

// DecodePartUnfreezeReq decodes a binary PartUnfreezeReq.
func DecodePartUnfreezeReq(b []byte) (PartUnfreezeReq, error) {
	r := newBinReader(b)
	var m PartUnfreezeReq
	var err error
	if m.GroupID, err = r.getUint32(); err != nil {
		return m, err
	}
	pid, err := r.getUint64()
	if err != nil {
		return m, err
	}
	m.PartitionID = partition.PartitionID(pid)
	expEp, err := r.getUint64()
	if err != nil {
		return m, err
	}
	m.ExpectedEpoch = partition.OwnershipEpoch(expEp)
	newEp, err := r.getUint64()
	if err != nil {
		return m, err
	}
	m.NewEpoch = partition.OwnershipEpoch(newEp)
	if err := r.checkExact(); err != nil {
		return m, err
	}
	return m, nil
}

// EncodePartUnfreezeResp encodes m into compact binary wire form.
func EncodePartUnfreezeResp(m PartUnfreezeResp) []byte {
	w := newBinWriter(1 + partWireErrorSizeHint(m.Err))
	w.putBool(m.Unfrozen)
	putPartWireError(&w, m.Err)
	return w.buf
}

// DecodePartUnfreezeResp decodes a binary PartUnfreezeResp.
func DecodePartUnfreezeResp(b []byte) (PartUnfreezeResp, error) {
	r := newBinReader(b)
	var m PartUnfreezeResp
	var err error
	if m.Unfrozen, err = getStrictBool(&r); err != nil {
		return m, err
	}
	if m.Err, err = getPartWireError(&r); err != nil {
		return m, err
	}
	if err := r.checkExact(); err != nil {
		return m, err
	}
	return m, nil
}

// --- 208 / 209: PartReclaimReq / PartReclaimResp ---

// EncodePartReclaimReq encodes m into compact binary wire form.
func EncodePartReclaimReq(m PartReclaimReq) []byte {
	w := newBinWriter(44)
	w.putUint32(m.GroupID)
	w.putUint64(uint64(m.PartitionID))
	w.putUint64(uint64(m.ReclaimBelowEpoch))
	w.putUint64(m.TargetGen)
	w.putUint64(uint64(m.ExpectedLocalEpoch))
	w.putUint64(uint64(m.ExpectedSnapEpoch))
	return w.buf
}

// DecodePartReclaimReq decodes a binary PartReclaimReq.
func DecodePartReclaimReq(b []byte) (PartReclaimReq, error) {
	r := newBinReader(b)
	var m PartReclaimReq
	var err error
	if m.GroupID, err = r.getUint32(); err != nil {
		return m, err
	}
	pid, err := r.getUint64()
	if err != nil {
		return m, err
	}
	m.PartitionID = partition.PartitionID(pid)
	belowEp, err := r.getUint64()
	if err != nil {
		return m, err
	}
	m.ReclaimBelowEpoch = partition.OwnershipEpoch(belowEp)
	if m.TargetGen, err = r.getUint64(); err != nil {
		return m, err
	}
	expLocalEp, err := r.getUint64()
	if err != nil {
		return m, err
	}
	m.ExpectedLocalEpoch = partition.OwnershipEpoch(expLocalEp)
	expSnapEp, err := r.getUint64()
	if err != nil {
		return m, err
	}
	m.ExpectedSnapEpoch = partition.OwnershipEpoch(expSnapEp)
	if err := r.checkExact(); err != nil {
		return m, err
	}
	return m, nil
}

// EncodePartReclaimResp encodes m into compact binary wire form.
func EncodePartReclaimResp(m PartReclaimResp) []byte {
	w := newBinWriter(1 + partWireErrorSizeHint(m.Err))
	w.putBool(m.Reclaimed)
	putPartWireError(&w, m.Err)
	return w.buf
}

// DecodePartReclaimResp decodes a binary PartReclaimResp.
func DecodePartReclaimResp(b []byte) (PartReclaimResp, error) {
	r := newBinReader(b)
	var m PartReclaimResp
	var err error
	if m.Reclaimed, err = getStrictBool(&r); err != nil {
		return m, err
	}
	if m.Err, err = getPartWireError(&r); err != nil {
		return m, err
	}
	if err := r.checkExact(); err != nil {
		return m, err
	}
	return m, nil
}
