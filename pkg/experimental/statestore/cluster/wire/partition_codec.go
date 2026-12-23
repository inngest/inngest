package wire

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

func getStrictBool(r *BinReader) (bool, error) {
	v, err := r.GetUint8()
	if err != nil {
		return false, err
	}
	if v > 1 {
		return false, fmt.Errorf("%w: invalid bool byte %d", ErrInvalidMessage, v)
	}
	return v == 1, nil
}

func getBoundedBytes(r *BinReader, maxLen uint32, field string) ([]byte, error) {
	n, err := r.GetUint32()
	if err != nil {
		return nil, err
	}
	if n > maxLen {
		return nil, fmt.Errorf("%w: %s length %d exceeds max %d", ErrInvalidMessage, field, n, maxLen)
	}
	if uint64(n) > uint64(r.Remaining()) {
		return nil, fmt.Errorf("%w: truncated %s len=%d rem=%d", ErrInvalidMessage, field, n, r.Remaining())
	}
	if n == 0 {
		return nil, nil
	}
	out := make([]byte, n)
	copy(out, r.B[r.Off:r.Off+int(n)])
	r.Off += int(n)
	return out, nil
}

func getBoundedString(r *BinReader, maxLen uint32, field string) (string, error) {
	n, err := r.GetUint32()
	if err != nil {
		return "", err
	}
	if n > maxLen {
		return "", fmt.Errorf("%w: %s length %d exceeds max %d", ErrInvalidMessage, field, n, maxLen)
	}
	if uint64(n) > uint64(r.Remaining()) {
		return "", fmt.Errorf("%w: truncated %s len=%d rem=%d", ErrInvalidMessage, field, n, r.Remaining())
	}
	if n == 0 {
		return "", nil
	}
	s := string(r.B[r.Off : r.Off+int(n)])
	r.Off += int(n)
	return s, nil
}

func putBoundedBytes(w *BinWriter, b []byte, maxLen uint32, field string) {
	if uint64(len(b)) > uint64(maxLen) {
		panic(fmt.Sprintf("cluster: partition codec: %s length %d exceeds max %d", field, len(b), maxLen))
	}
	w.PutBytes(b)
}

func clampWireErrMsg(msg string) string {
	if uint64(len(msg)) > uint64(MaxPartWireErrMsgBytes) {
		return msg[:MaxPartWireErrMsgBytes]
	}
	return msg
}

func putPartWireError(w *BinWriter, pe PartWireError) {
	if pe.Code == PartErrWire && pe.Wire.Code == WireErrNone {
		// Never emit an undecodable PartErrWire(WireErrNone) frame.
		pe = PartWireError{
			Code: PartErrGeneric,
			Msg:  "cluster: malformed remote partition wire error",
		}
	}
	w.PutUint16(uint16(pe.Code))
	switch pe.Code {
	case PartErrNone:
		return
	case PartErrWire:
		we := pe.Wire
		we.Msg = clampWireErrMsg(we.Msg)
		if uint64(len(we.Data)) > uint64(MaxPartWireErrDataBytes) {
			panic(fmt.Sprintf("cluster: partition codec: wire_err.data length %d exceeds max %d", len(we.Data), MaxPartWireErrDataBytes))
		}
		w.PutWireError(we)
	default:
		w.PutString(clampWireErrMsg(pe.Msg))
	}
}

func getPartWireError(r *BinReader) (PartWireError, error) {
	codeRaw, err := r.GetUint16()
	if err != nil {
		return PartWireError{}, err
	}
	code := PartErrorCode(codeRaw)
	switch code {
	case PartErrNone:
		return PartWireError{Code: PartErrNone}, nil
	case PartErrWire:
		wCodeRaw, err := r.GetUint16()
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

func putPartSnapEntries(w *BinWriter, entries []PartSnapEntry) {
	if uint64(len(entries)) > uint64(MaxPartSnapEntries) {
		panic(fmt.Sprintf("cluster: partition codec: snap entry count %d exceeds max %d", len(entries), MaxPartSnapEntries))
	}
	w.PutUint32(uint32(len(entries)))
	for i := range entries {
		putBoundedBytes(w, entries[i].Key, MaxPartBytesField, "snap_entry.key")
		putBoundedBytes(w, entries[i].Value, MaxPartBytesField, "snap_entry.value")
	}
}

func getPartSnapEntries(r *BinReader) ([]PartSnapEntry, error) {
	n, err := r.GetUint32()
	if err != nil {
		return nil, err
	}
	if n == 0 {
		return nil, nil
	}
	// Each entry encodes at minimum two uint32 length headers (8 bytes).
	if n > MaxPartSnapEntries || uint64(n) > uint64(r.Remaining()/8) || n > math.MaxInt32 {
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

func putPartTailBatches(w *BinWriter, batches []PartTailBatch) {
	if uint64(len(batches)) > uint64(MaxPartTailBatches) {
		panic(fmt.Sprintf("cluster: partition codec: tail batch count %d exceeds max %d", len(batches), MaxPartTailBatches))
	}
	w.PutUint32(uint32(len(batches)))
	for i := range batches {
		w.PutUint64(uint64(batches[i].FirstSeq))
		w.PutUint32(batches[i].BatchCount)
		putBoundedBytes(w, batches[i].Payload, MaxPartBytesField, "tail_batch.payload")
	}
}

func getPartTailBatches(r *BinReader) ([]PartTailBatch, error) {
	n, err := r.GetUint32()
	if err != nil {
		return nil, err
	}
	if n == 0 {
		return nil, nil
	}
	// Each batch encodes at minimum FirstSeq(8) + BatchCount(4) + PayloadLen(4) = 16 bytes.
	if n > MaxPartTailBatches || uint64(n) > uint64(r.Remaining()/16) || n > math.MaxInt32 {
		return nil, fmt.Errorf("%w: implausible tail batch count %d", ErrInvalidMessage, n)
	}
	out := make([]PartTailBatch, n)
	for i := range n {
		firstSeq, err := r.GetUint64()
		if err != nil {
			return nil, err
		}
		batchCount, err := r.GetUint32()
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
	w := NewBinWriter(size)
	w.PutUint32(m.GroupID)
	w.PutUint64(uint64(m.PartitionID))
	w.PutUint64(uint64(m.OwnershipEpoch))
	w.PutUint64(m.SnapID)
	putBoundedBytes(&w, m.Cursor, MaxPartCursorBytes, "snap_read.cursor")
	w.PutUint32(m.MaxBytes)
	if m.CloseOnly {
		w.PutUint8(1)
	}
	return w.Buf
}

// DecodePartSnapReadReq decodes a binary PartSnapReadReq.
func DecodePartSnapReadReq(b []byte) (PartSnapReadReq, error) {
	r := NewBinReader(b)
	var m PartSnapReadReq
	var err error
	if m.GroupID, err = r.GetUint32(); err != nil {
		return m, err
	}
	pid, err := r.GetUint64()
	if err != nil {
		return m, err
	}
	m.PartitionID = partition.PartitionID(pid)
	ep, err := r.GetUint64()
	if err != nil {
		return m, err
	}
	m.OwnershipEpoch = partition.OwnershipEpoch(ep)
	if m.SnapID, err = r.GetUint64(); err != nil {
		return m, err
	}
	if m.Cursor, err = getBoundedBytes(&r, MaxPartCursorBytes, "snap_read.cursor"); err != nil {
		return m, err
	}
	if m.MaxBytes, err = r.GetUint32(); err != nil {
		return m, err
	}
	if r.Remaining() > 0 {
		flag, err := r.GetUint8()
		if err != nil {
			return m, err
		}
		if flag != 1 {
			return m, fmt.Errorf("%w: invalid snap_read close_only flag %d", ErrInvalidMessage, flag)
		}
		m.CloseOnly = true
	}
	if err := r.CheckExact(); err != nil {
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
	w := NewBinWriter(hint)
	w.PutUint64(m.SnapID)
	w.PutUint64(uint64(m.SnapSeq))
	w.PutUint64(uint64(m.OwnershipEpoch))
	putPartSnapEntries(&w, m.Entries)
	putBoundedBytes(&w, m.NextCursor, MaxPartCursorBytes, "snap_read.next_cursor")
	w.PutBool(m.Done)
	putPartWireError(&w, m.Err)
	return w.Buf
}

// DecodePartSnapReadResp decodes a binary PartSnapReadResp.
func DecodePartSnapReadResp(b []byte) (PartSnapReadResp, error) {
	r := NewBinReader(b)
	var m PartSnapReadResp
	var err error
	if m.SnapID, err = r.GetUint64(); err != nil {
		return m, err
	}
	seq, err := r.GetUint64()
	if err != nil {
		return m, err
	}
	m.SnapSeq = partition.PartitionSeq(seq)
	ep, err := r.GetUint64()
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
	if err := r.CheckExact(); err != nil {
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
	w := NewBinWriter(hint)
	w.PutUint32(m.GroupID)
	w.PutUint64(uint64(m.PartitionID))
	w.PutUint64(uint64(m.ExpectedEpoch))
	w.PutUint64(m.SnapID)
	w.PutUint64(uint64(m.SnapSeq))
	putPartSnapEntries(&w, m.Entries)
	w.PutBool(m.Final)
	w.PutUint64(m.TargetGen)
	w.PutUint64(m.ChunkIndex)
	return w.Buf
}

// DecodePartSnapInstallReq decodes a binary PartSnapInstallReq.
func DecodePartSnapInstallReq(b []byte) (PartSnapInstallReq, error) {
	r := NewBinReader(b)
	var m PartSnapInstallReq
	var err error
	if m.GroupID, err = r.GetUint32(); err != nil {
		return m, err
	}
	pid, err := r.GetUint64()
	if err != nil {
		return m, err
	}
	m.PartitionID = partition.PartitionID(pid)
	ep, err := r.GetUint64()
	if err != nil {
		return m, err
	}
	m.ExpectedEpoch = partition.OwnershipEpoch(ep)
	if m.SnapID, err = r.GetUint64(); err != nil {
		return m, err
	}
	seq, err := r.GetUint64()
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
	if m.TargetGen, err = r.GetUint64(); err != nil {
		return m, err
	}
	if m.ChunkIndex, err = r.GetUint64(); err != nil {
		return m, err
	}
	if err := r.CheckExact(); err != nil {
		return m, err
	}
	return m, nil
}

// EncodePartSnapInstallResp encodes m into compact binary wire form.
func EncodePartSnapInstallResp(m PartSnapInstallResp) []byte {
	w := NewBinWriter(9 + partWireErrorSizeHint(m.Err))
	w.PutUint64(uint64(m.DurableSeq))
	w.PutBool(m.SnapInstalled)
	putPartWireError(&w, m.Err)
	return w.Buf
}

// DecodePartSnapInstallResp decodes a binary PartSnapInstallResp.
func DecodePartSnapInstallResp(b []byte) (PartSnapInstallResp, error) {
	r := NewBinReader(b)
	var m PartSnapInstallResp
	var err error
	seq, err := r.GetUint64()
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
	if err := r.CheckExact(); err != nil {
		return m, err
	}
	return m, nil
}

// --- 196 / 197: PartTailFetchReq / PartTailFetchResp ---

// EncodePartTailFetchReq encodes m into compact binary wire form.
func EncodePartTailFetchReq(m PartTailFetchReq) []byte {
	w := NewBinWriter(32)
	w.PutUint32(m.GroupID)
	w.PutUint64(uint64(m.PartitionID))
	w.PutUint64(uint64(m.OwnershipEpoch))
	w.PutUint64(uint64(m.AfterSeq))
	w.PutUint32(m.MaxBytes)
	return w.Buf
}

// DecodePartTailFetchReq decodes a binary PartTailFetchReq.
func DecodePartTailFetchReq(b []byte) (PartTailFetchReq, error) {
	r := NewBinReader(b)
	var m PartTailFetchReq
	var err error
	if m.GroupID, err = r.GetUint32(); err != nil {
		return m, err
	}
	pid, err := r.GetUint64()
	if err != nil {
		return m, err
	}
	m.PartitionID = partition.PartitionID(pid)
	ep, err := r.GetUint64()
	if err != nil {
		return m, err
	}
	m.OwnershipEpoch = partition.OwnershipEpoch(ep)
	afterSeq, err := r.GetUint64()
	if err != nil {
		return m, err
	}
	m.AfterSeq = partition.PartitionSeq(afterSeq)
	if m.MaxBytes, err = r.GetUint32(); err != nil {
		return m, err
	}
	if err := r.CheckExact(); err != nil {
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
	w := NewBinWriter(hint)
	putPartTailBatches(&w, m.Batches)
	w.PutUint64(uint64(m.CommittedSeq))
	w.PutBool(m.Frozen)
	w.PutUint64(uint64(m.FrozenAtSeq))
	putPartWireError(&w, m.Err)
	return w.Buf
}

// DecodePartTailFetchResp decodes a binary PartTailFetchResp.
func DecodePartTailFetchResp(b []byte) (PartTailFetchResp, error) {
	r := NewBinReader(b)
	var m PartTailFetchResp
	var err error
	if m.Batches, err = getPartTailBatches(&r); err != nil {
		return m, err
	}
	cseq, err := r.GetUint64()
	if err != nil {
		return m, err
	}
	m.CommittedSeq = partition.PartitionSeq(cseq)
	if m.Frozen, err = getStrictBool(&r); err != nil {
		return m, err
	}
	fseq, err := r.GetUint64()
	if err != nil {
		return m, err
	}
	m.FrozenAtSeq = partition.PartitionSeq(fseq)
	if m.Err, err = getPartWireError(&r); err != nil {
		return m, err
	}
	if err := r.CheckExact(); err != nil {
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
	w := NewBinWriter(hint)
	w.PutUint32(m.GroupID)
	w.PutUint64(uint64(m.PartitionID))
	w.PutUint64(uint64(m.ExpectedEpoch))
	putPartTailBatches(&w, m.Batches)
	w.PutUint64(m.TargetGen)
	return w.Buf
}

// DecodePartTailInstallReq decodes a binary PartTailInstallReq.
func DecodePartTailInstallReq(b []byte) (PartTailInstallReq, error) {
	r := NewBinReader(b)
	var m PartTailInstallReq
	var err error
	if m.GroupID, err = r.GetUint32(); err != nil {
		return m, err
	}
	pid, err := r.GetUint64()
	if err != nil {
		return m, err
	}
	m.PartitionID = partition.PartitionID(pid)
	ep, err := r.GetUint64()
	if err != nil {
		return m, err
	}
	m.ExpectedEpoch = partition.OwnershipEpoch(ep)
	if m.Batches, err = getPartTailBatches(&r); err != nil {
		return m, err
	}
	if m.TargetGen, err = r.GetUint64(); err != nil {
		return m, err
	}
	if err := r.CheckExact(); err != nil {
		return m, err
	}
	return m, nil
}

// EncodePartTailInstallResp encodes m into compact binary wire form.
func EncodePartTailInstallResp(m PartTailInstallResp) []byte {
	w := NewBinWriter(8 + partWireErrorSizeHint(m.Err))
	w.PutUint64(uint64(m.DurableSeq))
	putPartWireError(&w, m.Err)
	return w.Buf
}

// DecodePartTailInstallResp decodes a binary PartTailInstallResp.
func DecodePartTailInstallResp(b []byte) (PartTailInstallResp, error) {
	r := NewBinReader(b)
	var m PartTailInstallResp
	var err error
	seq, err := r.GetUint64()
	if err != nil {
		return m, err
	}
	m.DurableSeq = partition.PartitionSeq(seq)
	if m.Err, err = getPartWireError(&r); err != nil {
		return m, err
	}
	if err := r.CheckExact(); err != nil {
		return m, err
	}
	return m, nil
}

// --- 200 / 201: PartFreezeReq / PartFreezeResp ---

// EncodePartFreezeReq encodes m into compact binary wire form.
func EncodePartFreezeReq(m PartFreezeReq) []byte {
	w := NewBinWriter(20)
	w.PutUint32(m.GroupID)
	w.PutUint64(uint64(m.PartitionID))
	w.PutUint64(uint64(m.ExpectedEpoch))
	return w.Buf
}

// DecodePartFreezeReq decodes a binary PartFreezeReq.
func DecodePartFreezeReq(b []byte) (PartFreezeReq, error) {
	r := NewBinReader(b)
	var m PartFreezeReq
	var err error
	if m.GroupID, err = r.GetUint32(); err != nil {
		return m, err
	}
	pid, err := r.GetUint64()
	if err != nil {
		return m, err
	}
	m.PartitionID = partition.PartitionID(pid)
	ep, err := r.GetUint64()
	if err != nil {
		return m, err
	}
	m.ExpectedEpoch = partition.OwnershipEpoch(ep)
	if err := r.CheckExact(); err != nil {
		return m, err
	}
	return m, nil
}

// EncodePartFreezeResp encodes m into compact binary wire form.
func EncodePartFreezeResp(m PartFreezeResp) []byte {
	w := NewBinWriter(9 + partWireErrorSizeHint(m.Err))
	w.PutUint64(uint64(m.FrozenAtSeq))
	w.PutBool(m.Committed)
	putPartWireError(&w, m.Err)
	return w.Buf
}

// DecodePartFreezeResp decodes a binary PartFreezeResp.
func DecodePartFreezeResp(b []byte) (PartFreezeResp, error) {
	r := NewBinReader(b)
	var m PartFreezeResp
	var err error
	seq, err := r.GetUint64()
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
	if err := r.CheckExact(); err != nil {
		return m, err
	}
	return m, nil
}

// --- 202 / 203: PartStatusReq / PartStatusResp ---

// EncodePartStatusReq encodes m into compact binary wire form.
func EncodePartStatusReq(m PartStatusReq) []byte {
	w := NewBinWriter(12)
	w.PutUint32(m.GroupID)
	w.PutUint64(uint64(m.PartitionID))
	return w.Buf
}

// DecodePartStatusReq decodes a binary PartStatusReq.
func DecodePartStatusReq(b []byte) (PartStatusReq, error) {
	r := NewBinReader(b)
	var m PartStatusReq
	var err error
	if m.GroupID, err = r.GetUint32(); err != nil {
		return m, err
	}
	pid, err := r.GetUint64()
	if err != nil {
		return m, err
	}
	m.PartitionID = partition.PartitionID(pid)
	if err := r.CheckExact(); err != nil {
		return m, err
	}
	return m, nil
}

// EncodePartStatusResp encodes m into compact binary wire form.
func EncodePartStatusResp(m PartStatusResp) []byte {
	w := NewBinWriter(36 + partWireErrorSizeHint(m.Err))
	w.PutUint64(uint64(m.LocalEpoch))
	w.PutBool(m.Active)
	w.PutBool(m.Frozen)
	w.PutUint64(uint64(m.FrozenAtSeq))
	w.PutBool(m.Reclaimed)
	w.PutBool(m.SnapInstalled)
	w.PutUint64(uint64(m.SnapEpoch))
	w.PutUint64(uint64(m.DurableSeq))
	putPartWireError(&w, m.Err)
	return w.Buf
}

// DecodePartStatusResp decodes a binary PartStatusResp.
func DecodePartStatusResp(b []byte) (PartStatusResp, error) {
	r := NewBinReader(b)
	var m PartStatusResp
	var err error
	ep, err := r.GetUint64()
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
	fseq, err := r.GetUint64()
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
	snapEp, err := r.GetUint64()
	if err != nil {
		return m, err
	}
	m.SnapEpoch = partition.OwnershipEpoch(snapEp)
	dseq, err := r.GetUint64()
	if err != nil {
		return m, err
	}
	m.DurableSeq = partition.PartitionSeq(dseq)
	if m.Err, err = getPartWireError(&r); err != nil {
		return m, err
	}
	if err := r.CheckExact(); err != nil {
		return m, err
	}
	return m, nil
}

// --- 204 / 205: PartActivateReq / PartActivateResp ---

// EncodePartActivateReq encodes m into compact binary wire form.
func EncodePartActivateReq(m PartActivateReq) []byte {
	w := NewBinWriter(36)
	w.PutUint32(m.GroupID)
	w.PutUint64(uint64(m.PartitionID))
	w.PutUint64(uint64(m.Epoch))
	w.PutUint64(uint64(m.ExpectedSeq))
	w.PutUint64(m.TargetGen)
	return w.Buf
}

// DecodePartActivateReq decodes a binary PartActivateReq.
func DecodePartActivateReq(b []byte) (PartActivateReq, error) {
	r := NewBinReader(b)
	var m PartActivateReq
	var err error
	if m.GroupID, err = r.GetUint32(); err != nil {
		return m, err
	}
	pid, err := r.GetUint64()
	if err != nil {
		return m, err
	}
	m.PartitionID = partition.PartitionID(pid)
	ep, err := r.GetUint64()
	if err != nil {
		return m, err
	}
	m.Epoch = partition.OwnershipEpoch(ep)
	seq, err := r.GetUint64()
	if err != nil {
		return m, err
	}
	m.ExpectedSeq = partition.PartitionSeq(seq)
	if m.TargetGen, err = r.GetUint64(); err != nil {
		return m, err
	}
	if err := r.CheckExact(); err != nil {
		return m, err
	}
	return m, nil
}

// EncodePartActivateResp encodes m into compact binary wire form.
func EncodePartActivateResp(m PartActivateResp) []byte {
	w := NewBinWriter(1 + partWireErrorSizeHint(m.Err))
	w.PutBool(m.Activated)
	putPartWireError(&w, m.Err)
	return w.Buf
}

// DecodePartActivateResp decodes a binary PartActivateResp.
func DecodePartActivateResp(b []byte) (PartActivateResp, error) {
	r := NewBinReader(b)
	var m PartActivateResp
	var err error
	if m.Activated, err = getStrictBool(&r); err != nil {
		return m, err
	}
	if m.Err, err = getPartWireError(&r); err != nil {
		return m, err
	}
	if err := r.CheckExact(); err != nil {
		return m, err
	}
	return m, nil
}

// --- 206 / 207: PartUnfreezeReq / PartUnfreezeResp ---

// EncodePartUnfreezeReq encodes m into compact binary wire form.
func EncodePartUnfreezeReq(m PartUnfreezeReq) []byte {
	w := NewBinWriter(28)
	w.PutUint32(m.GroupID)
	w.PutUint64(uint64(m.PartitionID))
	w.PutUint64(uint64(m.ExpectedEpoch))
	w.PutUint64(uint64(m.NewEpoch))
	return w.Buf
}

// DecodePartUnfreezeReq decodes a binary PartUnfreezeReq.
func DecodePartUnfreezeReq(b []byte) (PartUnfreezeReq, error) {
	r := NewBinReader(b)
	var m PartUnfreezeReq
	var err error
	if m.GroupID, err = r.GetUint32(); err != nil {
		return m, err
	}
	pid, err := r.GetUint64()
	if err != nil {
		return m, err
	}
	m.PartitionID = partition.PartitionID(pid)
	expEp, err := r.GetUint64()
	if err != nil {
		return m, err
	}
	m.ExpectedEpoch = partition.OwnershipEpoch(expEp)
	newEp, err := r.GetUint64()
	if err != nil {
		return m, err
	}
	m.NewEpoch = partition.OwnershipEpoch(newEp)
	if err := r.CheckExact(); err != nil {
		return m, err
	}
	return m, nil
}

// EncodePartUnfreezeResp encodes m into compact binary wire form.
func EncodePartUnfreezeResp(m PartUnfreezeResp) []byte {
	w := NewBinWriter(1 + partWireErrorSizeHint(m.Err))
	w.PutBool(m.Unfrozen)
	putPartWireError(&w, m.Err)
	return w.Buf
}

// DecodePartUnfreezeResp decodes a binary PartUnfreezeResp.
func DecodePartUnfreezeResp(b []byte) (PartUnfreezeResp, error) {
	r := NewBinReader(b)
	var m PartUnfreezeResp
	var err error
	if m.Unfrozen, err = getStrictBool(&r); err != nil {
		return m, err
	}
	if m.Err, err = getPartWireError(&r); err != nil {
		return m, err
	}
	if err := r.CheckExact(); err != nil {
		return m, err
	}
	return m, nil
}

// --- 208 / 209: PartReclaimReq / PartReclaimResp ---

// EncodePartReclaimReq encodes m into compact binary wire form.
func EncodePartReclaimReq(m PartReclaimReq) []byte {
	w := NewBinWriter(44)
	w.PutUint32(m.GroupID)
	w.PutUint64(uint64(m.PartitionID))
	w.PutUint64(uint64(m.ReclaimBelowEpoch))
	w.PutUint64(m.TargetGen)
	w.PutUint64(uint64(m.ExpectedLocalEpoch))
	w.PutUint64(uint64(m.ExpectedSnapEpoch))
	return w.Buf
}

// DecodePartReclaimReq decodes a binary PartReclaimReq.
func DecodePartReclaimReq(b []byte) (PartReclaimReq, error) {
	r := NewBinReader(b)
	var m PartReclaimReq
	var err error
	if m.GroupID, err = r.GetUint32(); err != nil {
		return m, err
	}
	pid, err := r.GetUint64()
	if err != nil {
		return m, err
	}
	m.PartitionID = partition.PartitionID(pid)
	belowEp, err := r.GetUint64()
	if err != nil {
		return m, err
	}
	m.ReclaimBelowEpoch = partition.OwnershipEpoch(belowEp)
	if m.TargetGen, err = r.GetUint64(); err != nil {
		return m, err
	}
	expLocalEp, err := r.GetUint64()
	if err != nil {
		return m, err
	}
	m.ExpectedLocalEpoch = partition.OwnershipEpoch(expLocalEp)
	expSnapEp, err := r.GetUint64()
	if err != nil {
		return m, err
	}
	m.ExpectedSnapEpoch = partition.OwnershipEpoch(expSnapEp)
	if err := r.CheckExact(); err != nil {
		return m, err
	}
	return m, nil
}

// EncodePartReclaimResp encodes m into compact binary wire form.
func EncodePartReclaimResp(m PartReclaimResp) []byte {
	w := NewBinWriter(1 + partWireErrorSizeHint(m.Err))
	w.PutBool(m.Reclaimed)
	putPartWireError(&w, m.Err)
	return w.Buf
}

// DecodePartReclaimResp decodes a binary PartReclaimResp.
func DecodePartReclaimResp(b []byte) (PartReclaimResp, error) {
	r := NewBinReader(b)
	var m PartReclaimResp
	var err error
	if m.Reclaimed, err = getStrictBool(&r); err != nil {
		return m, err
	}
	if m.Err, err = getPartWireError(&r); err != nil {
		return m, err
	}
	if err := r.CheckExact(); err != nil {
		return m, err
	}
	return m, nil
}
