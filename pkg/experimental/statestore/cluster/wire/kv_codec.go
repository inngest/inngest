package wire

import (
	"fmt"
	"math"
	"time"

	"github.com/inngest/inngest/pkg/experimental/statestore"
	"github.com/inngest/inngest/pkg/experimental/statestore/cluster/tcp"
	"github.com/inngest/inngest/pkg/experimental/statestore/kvstore"
	"github.com/inngest/inngest/pkg/experimental/statestore/partition"
)

const (
	KVClientHeaderSize = 36 // ShardID(4) + Epoch(8) + TableVersion(8) + PartitionID(8) + OwnershipEpoch(8)
	kvKeyFixedSize     = 36 // Tenant(32) + Kind(1) + NSLen(1) + DirLen(1) + NameLen(1)
	KVMetaWireSize     = 40 // Version(8) + ExpiresAtMS(8) + ValueLen(4) + Count(4) + Bytes(8) + LastSeq(8)
	kvListStatWireSize = 28 // Count(4) + Bytes(8) + LastSeq(8) + ExpiresAtMS(8)
	kvItemMinWireSize  = KVListPeekItemWireOverhead
)

func (w *BinWriter) putKVClientHeader(h ClientHeader) {
	w.PutUint32(h.ShardID)
	w.PutUint64(h.Epoch)
	w.PutUint64(h.TableVersion)
	w.PutUint64(uint64(h.PartitionID))
	w.PutUint64(uint64(h.OwnershipEpoch))
}

func (r *BinReader) getKVClientHeader() (ClientHeader, error) {
	var h ClientHeader
	var err error
	if h.ShardID, err = r.GetUint32(); err != nil {
		return h, err
	}
	if h.Epoch, err = r.GetUint64(); err != nil {
		return h, err
	}
	if h.TableVersion, err = r.GetUint64(); err != nil {
		return h, err
	}
	pid, err := r.GetUint64()
	if err != nil {
		return h, err
	}
	h.PartitionID = partition.PartitionID(pid)
	ep, err := r.GetUint64()
	if err != nil {
		return h, err
	}
	h.OwnershipEpoch = partition.OwnershipEpoch(ep)
	return h, nil
}

func ValidateKVKeyBounds(k kvstore.Key) error {
	if k.NSLen > kvstore.MaxNamespaceLen || k.DirLen > kvstore.MaxDirectoryLen || k.NameLen > kvstore.MaxNameLen {
		return fmt.Errorf("%w: key part lengths ns=%d (max %d) dir=%d (max %d) name=%d (max %d)",
			kvstore.ErrInvalidKey, k.NSLen, kvstore.MaxNamespaceLen, k.DirLen, kvstore.MaxDirectoryLen, k.NameLen, kvstore.MaxNameLen)
	}
	return nil
}

func KVKeyWireSize(k kvstore.Key) int {
	return kvKeyFixedSize + int(k.NSLen) + int(k.DirLen) + int(k.NameLen)
}

func WireErrHint(we WireError) int {
	if we.Code == WireErrNone {
		return 2
	}
	return 2 + 4 + len(we.Msg) + 4 + len(we.Data)
}

func (w *BinWriter) putKVKey(k kvstore.Key) {
	w.Buf = append(w.Buf, k.Tenant[:]...)
	w.PutUint8(uint8(k.Kind))
	w.PutUint8(k.NSLen)
	w.Buf = append(w.Buf, k.NS[:k.NSLen]...)
	w.PutUint8(k.DirLen)
	w.Buf = append(w.Buf, k.Dir[:k.DirLen]...)
	w.PutUint8(k.NameLen)
	w.Buf = append(w.Buf, k.Name[:k.NameLen]...)
}

func (r *BinReader) getKVKey() (kvstore.Key, error) {
	var k kvstore.Key
	if r.Remaining() < 32 {
		return k, fmt.Errorf("%w: truncated kv key tenant", ErrInvalidMessage)
	}
	copy(k.Tenant[:], r.B[r.Off:r.Off+32])
	r.Off += 32

	kind, err := r.GetUint8()
	if err != nil {
		return k, err
	}
	k.Kind = kvstore.Kind(kind)

	nsLen, err := r.GetUint8()
	if err != nil {
		return k, err
	}
	if nsLen > kvstore.MaxNamespaceLen {
		return k, fmt.Errorf("%w: kv key ns len %d exceeds %d", ErrInvalidMessage, nsLen, kvstore.MaxNamespaceLen)
	}
	if r.Remaining() < int(nsLen) {
		return k, fmt.Errorf("%w: truncated kv key ns len=%d rem=%d", ErrInvalidMessage, nsLen, r.Remaining())
	}
	k.NSLen = nsLen
	copy(k.NS[:nsLen], r.B[r.Off:r.Off+int(nsLen)])
	r.Off += int(nsLen)

	dirLen, err := r.GetUint8()
	if err != nil {
		return k, err
	}
	if dirLen > kvstore.MaxDirectoryLen {
		return k, fmt.Errorf("%w: kv key dir len %d exceeds %d", ErrInvalidMessage, dirLen, kvstore.MaxDirectoryLen)
	}
	if r.Remaining() < int(dirLen) {
		return k, fmt.Errorf("%w: truncated kv key dir len=%d rem=%d", ErrInvalidMessage, dirLen, r.Remaining())
	}
	k.DirLen = dirLen
	copy(k.Dir[:dirLen], r.B[r.Off:r.Off+int(dirLen)])
	r.Off += int(dirLen)

	nameLen, err := r.GetUint8()
	if err != nil {
		return k, err
	}
	if nameLen > kvstore.MaxNameLen {
		return k, fmt.Errorf("%w: kv key name len %d exceeds %d", ErrInvalidMessage, nameLen, kvstore.MaxNameLen)
	}
	if r.Remaining() < int(nameLen) {
		return k, fmt.Errorf("%w: truncated kv key name len=%d rem=%d", ErrInvalidMessage, nameLen, r.Remaining())
	}
	k.NameLen = nameLen
	copy(k.Name[:nameLen], r.B[r.Off:r.Off+int(nameLen)])
	r.Off += int(nameLen)
	return k, nil
}

func (w *BinWriter) putKVMeta(m kvstore.Meta) {
	w.PutUint64(m.Version)
	w.PutInt64(m.ExpiresAtMS)
	w.PutUint32(m.ValueLen)
	w.PutUint32(m.Count)
	w.PutUint64(m.Bytes)
	w.PutUint64(m.LastSeq)
}

func (r *BinReader) getKVMeta() (kvstore.Meta, error) {
	var m kvstore.Meta
	if r.Remaining() < KVMetaWireSize {
		return m, fmt.Errorf("%w: truncated kv meta", ErrInvalidMessage)
	}
	var err error
	if m.Version, err = r.GetUint64(); err != nil {
		return m, err
	}
	if m.ExpiresAtMS, err = r.GetInt64(); err != nil {
		return m, err
	}
	if m.ValueLen, err = r.GetUint32(); err != nil {
		return m, err
	}
	if m.Count, err = r.GetUint32(); err != nil {
		return m, err
	}
	if m.Bytes, err = r.GetUint64(); err != nil {
		return m, err
	}
	if m.LastSeq, err = r.GetUint64(); err != nil {
		return m, err
	}
	return m, nil
}

func (w *BinWriter) putKVListStat(st kvstore.ListStat) {
	w.PutUint32(st.Count)
	w.PutUint64(st.Bytes)
	w.PutUint64(st.LastSeq)
	w.PutInt64(st.ExpiresAtMS)
}

func (r *BinReader) getKVListStat() (kvstore.ListStat, error) {
	var st kvstore.ListStat
	if r.Remaining() < kvListStatWireSize {
		return st, fmt.Errorf("%w: truncated kv list stat", ErrInvalidMessage)
	}
	var err error
	if st.Count, err = r.GetUint32(); err != nil {
		return st, err
	}
	if st.Bytes, err = r.GetUint64(); err != nil {
		return st, err
	}
	if st.LastSeq, err = r.GetUint64(); err != nil {
		return st, err
	}
	if st.ExpiresAtMS, err = r.GetInt64(); err != nil {
		return st, err
	}
	return st, nil
}

func (w *BinWriter) putKVItem(it kvstore.Item) {
	w.PutString(it.ID)
	w.PutUint64(it.Seq)
	w.PutBytes(it.Value)
}

func (r *BinReader) getBytesBorrowed() ([]byte, error) {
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
	out := r.B[r.Off : r.Off+int(n) : r.Off+int(n)]
	r.Off += int(n)
	return out, nil
}

func (r *BinReader) getKVItem() (kvstore.Item, error) {
	return r.getKVItemWithBorrow(false)
}

func (r *BinReader) getKVItemWithBorrow(borrowValue bool) (kvstore.Item, error) {
	var it kvstore.Item
	var err error
	if it.ID, err = r.GetString(); err != nil {
		return it, err
	}
	if it.Seq, err = r.GetUint64(); err != nil {
		return it, err
	}
	if borrowValue {
		if it.Value, err = r.getBytesBorrowed(); err != nil {
			return it, err
		}
	} else {
		if it.Value, err = r.GetBytes(); err != nil {
			return it, err
		}
	}
	return it, nil
}

func (w *BinWriter) putOptUint64(v *uint64) {
	if v == nil {
		w.PutBool(false)
		return
	}
	w.PutBool(true)
	w.PutUint64(*v)
}

func (r *BinReader) getOptUint64() (*uint64, error) {
	has, err := r.GetBool()
	if err != nil || !has {
		return nil, err
	}
	v, err := r.GetUint64()
	if err != nil {
		return nil, err
	}
	return &v, nil
}

func (w *BinWriter) putOptInt64(v *int64) {
	if v == nil {
		w.PutBool(false)
		return
	}
	w.PutBool(true)
	w.PutInt64(*v)
}

func (r *BinReader) getOptInt64() (*int64, error) {
	has, err := r.GetBool()
	if err != nil || !has {
		return nil, err
	}
	v, err := r.GetInt64()
	if err != nil {
		return nil, err
	}
	return &v, nil
}

func (r *BinReader) getBoundedStringSlice(maxCount int) ([]string, error) {
	present, err := r.GetBool()
	if err != nil {
		return nil, err
	}
	if !present {
		return nil, nil
	}
	n, err := r.GetUint32()
	if err != nil {
		return nil, err
	}
	if maxCount >= 0 && uint64(n) > uint64(maxCount) {
		return nil, fmt.Errorf("%w: string slice len %d exceeds maximum %d", ErrInvalidMessage, n, maxCount)
	}
	if uint64(n) > uint64(r.Remaining()/4+1) || n > math.MaxInt32 {
		return nil, fmt.Errorf("%w: implausible string slice len %d", ErrInvalidMessage, n)
	}
	out := make([]string, n)
	for i := range n {
		s, err := r.GetString()
		if err != nil {
			return nil, err
		}
		out[i] = s
	}
	return out, nil
}

// --- KVGet ---

// EncodeKVGetReq encodes KVGetReq to compact binary form.
func EncodeKVGetReq(req KVGetReq) ([]byte, error) {
	return AppendKVGetReq(nil, req)
}

func AppendKVGetReq(dst []byte, req KVGetReq) ([]byte, error) {
	if err := ValidateKVKeyBounds(req.Key); err != nil {
		return nil, err
	}
	w := newBinWriterInto(dst, KVClientHeaderSize+KVKeyWireSize(req.Key))
	w.putKVClientHeader(req.Header)
	w.putKVKey(req.Key)
	return w.Buf, nil
}

// DecodeKVGetReq decodes KVGetReq from binary bytes.
func DecodeKVGetReq(b []byte) (KVGetReq, error) {
	r := NewBinReader(b)
	var req KVGetReq
	var err error
	if req.Header, err = r.getKVClientHeader(); err != nil {
		return req, err
	}
	if req.Key, err = r.getKVKey(); err != nil {
		return req, err
	}
	if err := r.CheckDone(); err != nil {
		return req, err
	}
	return req, nil
}

// kvGetRespEncodedLen returns the exact wire byte length of a non-error
// KVGetResp for a value of valLen bytes:
// WireErrNone(2) + Meta(kvMetaWireSize) + ValueLen(4) + valLen.
func KVGetRespEncodedLen(valLen int) int {
	return 2 + KVMetaWireSize + 4 + valLen
}

// EncodeKVGetResp encodes KVGetResp to compact binary form.
func EncodeKVGetResp(resp KVGetResp) ([]byte, error) {
	if uint64(len(resp.Value)) > math.MaxUint32 {
		return nil, fmt.Errorf("%w: kv get value length %d exceeds uint32", ErrInvalidMessage, len(resp.Value))
	}
	hint := WireErrHint(resp.Err)
	if resp.Err.Code == WireErrNone {
		hint += KVMetaWireSize + 4 + len(resp.Value)
	}
	w := NewBinWriter(hint)
	w.PutWireError(resp.Err)
	if resp.Err.Code == WireErrNone {
		w.putKVMeta(resp.Meta)
		w.PutBytes(resp.Value)
	}
	return w.Buf, nil
}

// DecodeKVGetResp decodes KVGetResp from binary bytes.
func DecodeKVGetResp(b []byte) (KVGetResp, error) {
	r := NewBinReader(b)
	var resp KVGetResp
	var err error
	if resp.Err, err = r.GetWireError(); err != nil {
		return resp, err
	}
	if resp.Err.Code == WireErrNone {
		if resp.Meta, err = r.getKVMeta(); err != nil {
			return resp, err
		}
		if resp.Value, err = r.GetBytes(); err != nil {
			return resp, err
		}
	}
	if err := r.CheckDone(); err != nil {
		return resp, err
	}
	return resp, nil
}

// --- KVSet ---

// EncodeKVSetReq encodes KVSetReq to compact binary form.
func EncodeKVSetReq(req KVSetReq) ([]byte, error) {
	return AppendKVSetReq(nil, req)
}

func AppendKVSetReq(dst []byte, req KVSetReq) ([]byte, error) {
	if err := ValidateKVKeyBounds(req.Key); err != nil {
		return nil, err
	}
	if uint64(len(req.Value)) > math.MaxUint32 {
		return nil, fmt.Errorf("%w: kv set value length %d exceeds uint32", ErrInvalidMessage, len(req.Value))
	}
	hint := KVClientHeaderSize + KVKeyWireSize(req.Key) + 4 + len(req.Value) + 9 + 16
	w := newBinWriterInto(dst, hint)
	w.putKVClientHeader(req.Header)
	w.putKVKey(req.Key)
	w.PutBytes(req.Value)
	w.putOptUint64(req.Expected)
	w.PutInt64(int64(req.TTL))
	w.PutInt64(req.ExpiresAtMS)
	return w.Buf, nil
}

// DecodeKVSetReq decodes KVSetReq from binary bytes.
func DecodeKVSetReq(b []byte) (KVSetReq, error) {
	return decodeKVSetReq(b, false)
}

// decodeKVSetReqBorrowed decodes KVSetReq while borrowing req.Value directly
// from b. Callers must not retain req.Value after b is reused or released.
func DecodeKVSetReqBorrowed(b []byte) (KVSetReq, error) {
	return decodeKVSetReq(b, true)
}

func decodeKVSetReq(b []byte, borrowValue bool) (KVSetReq, error) {
	r := NewBinReader(b)
	var req KVSetReq
	var err error
	if req.Header, err = r.getKVClientHeader(); err != nil {
		return req, err
	}
	if req.Key, err = r.getKVKey(); err != nil {
		return req, err
	}
	if borrowValue {
		if req.Value, err = r.getBytesBorrowed(); err != nil {
			return req, err
		}
	} else {
		if req.Value, err = r.GetBytes(); err != nil {
			return req, err
		}
	}
	if req.Expected, err = r.getOptUint64(); err != nil {
		return req, err
	}
	ttlNS, err := r.GetInt64()
	if err != nil {
		return req, err
	}
	req.TTL = time.Duration(ttlNS)
	if req.ExpiresAtMS, err = r.GetInt64(); err != nil {
		return req, err
	}
	if err := r.CheckDone(); err != nil {
		return req, err
	}
	return req, nil
}

// EncodeKVSetResp encodes KVSetResp to compact binary form.
func EncodeKVSetResp(resp KVSetResp) ([]byte, error) {
	hint := WireErrHint(resp.Err)
	if resp.Err.Code == WireErrNone {
		hint += KVMetaWireSize
	}
	w := NewBinWriter(hint)
	w.PutWireError(resp.Err)
	if resp.Err.Code == WireErrNone {
		w.putKVMeta(resp.Meta)
	}
	return w.Buf, nil
}

// DecodeKVSetResp decodes KVSetResp from binary bytes.
func DecodeKVSetResp(b []byte) (KVSetResp, error) {
	r := NewBinReader(b)
	var resp KVSetResp
	var err error
	if resp.Err, err = r.GetWireError(); err != nil {
		return resp, err
	}
	if resp.Err.Code == WireErrNone {
		if resp.Meta, err = r.getKVMeta(); err != nil {
			return resp, err
		}
	}
	if err := r.CheckDone(); err != nil {
		return resp, err
	}
	return resp, nil
}

// --- KVDelete ---

// EncodeKVDeleteReq encodes KVDeleteReq to compact binary form.
func EncodeKVDeleteReq(req KVDeleteReq) ([]byte, error) {
	return AppendKVDeleteReq(nil, req)
}

func AppendKVDeleteReq(dst []byte, req KVDeleteReq) ([]byte, error) {
	if err := ValidateKVKeyBounds(req.Key); err != nil {
		return nil, err
	}
	hint := KVClientHeaderSize + KVKeyWireSize(req.Key) + 18
	w := newBinWriterInto(dst, hint)
	w.putKVClientHeader(req.Header)
	w.putKVKey(req.Key)
	w.putOptUint64(req.Expected)
	w.putOptInt64(req.ExpectedExpiresAtMS)
	return w.Buf, nil
}

// DecodeKVDeleteReq decodes KVDeleteReq from binary bytes.
func DecodeKVDeleteReq(b []byte) (KVDeleteReq, error) {
	r := NewBinReader(b)
	var req KVDeleteReq
	var err error
	if req.Header, err = r.getKVClientHeader(); err != nil {
		return req, err
	}
	if req.Key, err = r.getKVKey(); err != nil {
		return req, err
	}
	if req.Expected, err = r.getOptUint64(); err != nil {
		return req, err
	}
	if req.ExpectedExpiresAtMS, err = r.getOptInt64(); err != nil {
		return req, err
	}
	if err := r.CheckDone(); err != nil {
		return req, err
	}
	return req, nil
}

// EncodeKVDeleteResp encodes KVDeleteResp to compact binary form.
func EncodeKVDeleteResp(resp KVDeleteResp) ([]byte, error) {
	w := NewBinWriter(WireErrHint(resp.Err))
	w.PutWireError(resp.Err)
	return w.Buf, nil
}

// DecodeKVDeleteResp decodes KVDeleteResp from binary bytes.
func DecodeKVDeleteResp(b []byte) (KVDeleteResp, error) {
	r := NewBinReader(b)
	var resp KVDeleteResp
	var err error
	if resp.Err, err = r.GetWireError(); err != nil {
		return resp, err
	}
	if err := r.CheckDone(); err != nil {
		return resp, err
	}
	return resp, nil
}

// --- KVExtend ---

// EncodeKVExtendReq encodes KVExtendReq to compact binary form.
func EncodeKVExtendReq(req KVExtendReq) ([]byte, error) {
	return AppendKVExtendReq(nil, req)
}

func AppendKVExtendReq(dst []byte, req KVExtendReq) ([]byte, error) {
	if err := ValidateKVKeyBounds(req.Key); err != nil {
		return nil, err
	}
	hint := KVClientHeaderSize + KVKeyWireSize(req.Key) + 8
	w := newBinWriterInto(dst, hint)
	w.putKVClientHeader(req.Header)
	w.putKVKey(req.Key)
	w.PutInt64(req.ExpiresAtMS)
	return w.Buf, nil
}

// DecodeKVExtendReq decodes KVExtendReq from binary bytes.
func DecodeKVExtendReq(b []byte) (KVExtendReq, error) {
	r := NewBinReader(b)
	var req KVExtendReq
	var err error
	if req.Header, err = r.getKVClientHeader(); err != nil {
		return req, err
	}
	if req.Key, err = r.getKVKey(); err != nil {
		return req, err
	}
	if req.ExpiresAtMS, err = r.GetInt64(); err != nil {
		return req, err
	}
	if err := r.CheckDone(); err != nil {
		return req, err
	}
	return req, nil
}

// EncodeKVExtendResp encodes KVExtendResp to compact binary form.
func EncodeKVExtendResp(resp KVExtendResp) ([]byte, error) {
	w := NewBinWriter(WireErrHint(resp.Err))
	w.PutWireError(resp.Err)
	return w.Buf, nil
}

// DecodeKVExtendResp decodes KVExtendResp from binary bytes.
func DecodeKVExtendResp(b []byte) (KVExtendResp, error) {
	r := NewBinReader(b)
	var resp KVExtendResp
	var err error
	if resp.Err, err = r.GetWireError(); err != nil {
		return resp, err
	}
	if err := r.CheckDone(); err != nil {
		return resp, err
	}
	return resp, nil
}

// --- KVListPush ---

// EncodeKVListPushReq encodes KVListPushReq to compact binary form.
func EncodeKVListPushReq(req KVListPushReq) ([]byte, error) {
	return AppendKVListPushReq(nil, req)
}

func AppendKVListPushReq(dst []byte, req KVListPushReq) ([]byte, error) {
	if err := ValidateKVKeyBounds(req.Key); err != nil {
		return nil, err
	}
	if uint64(len(req.Item.ID)) > math.MaxUint32 || uint64(len(req.Item.Value)) > math.MaxUint32 {
		return nil, fmt.Errorf("%w: kv list item field exceeds uint32", ErrInvalidMessage)
	}
	hint := KVClientHeaderSize + KVKeyWireSize(req.Key) + kvItemMinWireSize + len(req.Item.ID) + len(req.Item.Value) + 1 + 32
	w := newBinWriterInto(dst, hint)
	w.putKVClientHeader(req.Header)
	w.putKVKey(req.Key)
	w.putKVItem(req.Item)
	w.PutBool(req.Overwrite)
	w.PutInt64(int64(req.MaxItems))
	w.PutInt64(req.MaxBytes)
	w.PutInt64(int64(req.TTL))
	w.PutInt64(req.ExpiresAtMS)
	return w.Buf, nil
}

// DecodeKVListPushReq decodes KVListPushReq from binary bytes.
func DecodeKVListPushReq(b []byte) (KVListPushReq, error) {
	return decodeKVListPushReq(b, false)
}

// decodeKVListPushReqBorrowed decodes KVListPushReq while borrowing
// req.Item.Value directly from b. Callers must not retain req.Item.Value after
// b is reused or released.
func DecodeKVListPushReqBorrowed(b []byte) (KVListPushReq, error) {
	return decodeKVListPushReq(b, true)
}

func decodeKVListPushReq(b []byte, borrowValue bool) (KVListPushReq, error) {
	r := NewBinReader(b)
	var req KVListPushReq
	var err error
	if req.Header, err = r.getKVClientHeader(); err != nil {
		return req, err
	}
	if req.Key, err = r.getKVKey(); err != nil {
		return req, err
	}
	if req.Item, err = r.getKVItemWithBorrow(borrowValue); err != nil {
		return req, err
	}
	if req.Overwrite, err = r.GetBool(); err != nil {
		return req, err
	}
	maxItems, err := r.GetInt64()
	if err != nil {
		return req, err
	}
	req.MaxItems = int(maxItems)
	if req.MaxBytes, err = r.GetInt64(); err != nil {
		return req, err
	}
	ttlNS, err := r.GetInt64()
	if err != nil {
		return req, err
	}
	req.TTL = time.Duration(ttlNS)
	if req.ExpiresAtMS, err = r.GetInt64(); err != nil {
		return req, err
	}
	if err := r.CheckDone(); err != nil {
		return req, err
	}
	return req, nil
}

// EncodeKVListPushResp encodes KVListPushResp to compact binary form.
func EncodeKVListPushResp(resp KVListPushResp) ([]byte, error) {
	hint := WireErrHint(resp.Err)
	if resp.Err.Code == WireErrNone {
		hint++
	}
	w := NewBinWriter(hint)
	w.PutWireError(resp.Err)
	if resp.Err.Code == WireErrNone {
		w.PutBool(resp.Pushed)
	}
	return w.Buf, nil
}

// DecodeKVListPushResp decodes KVListPushResp from binary bytes.
func DecodeKVListPushResp(b []byte) (KVListPushResp, error) {
	r := NewBinReader(b)
	var resp KVListPushResp
	var err error
	if resp.Err, err = r.GetWireError(); err != nil {
		return resp, err
	}
	if resp.Err.Code == WireErrNone {
		if resp.Pushed, err = r.GetBool(); err != nil {
			return resp, err
		}
	}
	if err := r.CheckDone(); err != nil {
		return resp, err
	}
	return resp, nil
}

// --- KVListPeek ---

// EncodeKVListPeekReq encodes KVListPeekReq to compact binary form.
func EncodeKVListPeekReq(req KVListPeekReq) ([]byte, error) {
	return AppendKVListPeekReq(nil, req)
}

func AppendKVListPeekReq(dst []byte, req KVListPeekReq) ([]byte, error) {
	if err := ValidateKVKeyBounds(req.Key); err != nil {
		return nil, err
	}
	hint := KVClientHeaderSize + KVKeyWireSize(req.Key) + 24
	w := newBinWriterInto(dst, hint)
	w.putKVClientHeader(req.Header)
	w.putKVKey(req.Key)
	w.PutInt64(int64(req.Limit))
	w.PutUint64(req.MinSeq)
	w.PutUint64(req.MaxSeq)
	return w.Buf, nil
}

// DecodeKVListPeekReq decodes KVListPeekReq from binary bytes.
func DecodeKVListPeekReq(b []byte) (KVListPeekReq, error) {
	r := NewBinReader(b)
	var req KVListPeekReq
	var err error
	if req.Header, err = r.getKVClientHeader(); err != nil {
		return req, err
	}
	if req.Key, err = r.getKVKey(); err != nil {
		return req, err
	}
	limit, err := r.GetInt64()
	if err != nil {
		return req, err
	}
	req.Limit = int(limit)
	if req.MinSeq, err = r.GetUint64(); err != nil {
		return req, err
	}
	if req.MaxSeq, err = r.GetUint64(); err != nil {
		return req, err
	}
	if err := r.CheckDone(); err != nil {
		return req, err
	}
	return req, nil
}

// EncodeKVListPeekResp encodes KVListPeekResp to compact binary form. It
// computes the exact encoded byte length in one pass and allocates once. If a
// non-error response would exceed MaxKVListPeekResponseBytes, it encodes a
// compact kvstore.ErrTooLarge wire error response instead of allocating an
// oversized frame.
func EncodeKVListPeekResp(resp KVListPeekResp) ([]byte, error) {
	if resp.Err.Code != WireErrNone {
		w := NewBinWriter(WireErrHint(resp.Err))
		w.PutWireError(resp.Err)
		return w.Buf, nil
	}
	if uint64(len(resp.Items)) > math.MaxUint32 {
		return nil, fmt.Errorf("%w: kv list item count %d exceeds uint32", ErrInvalidMessage, len(resp.Items))
	}
	total := uint64(KVListPeekRespHeaderBytes)
	for i := range resp.Items {
		idLen := uint64(len(resp.Items[i].ID))
		valLen := uint64(len(resp.Items[i].Value))
		if idLen > math.MaxUint32 || valLen > math.MaxUint32 {
			return nil, fmt.Errorf("%w: kv list item field exceeds uint32", ErrInvalidMessage)
		}
		itemBytes := uint64(KVListPeekItemWireOverhead) + idLen + valLen
		if itemBytes > MaxKVListPeekResponseBytes || total > MaxKVListPeekResponseBytes-itemBytes {
			we := EncodeWireError(fmt.Errorf("%w: kv list peek response exceeds %d bytes", kvstore.ErrTooLarge, MaxKVListPeekResponseBytes))
			w := NewBinWriter(WireErrHint(we))
			w.PutWireError(we)
			return w.Buf, nil
		}
		total += itemBytes
	}
	w := NewBinWriter(int(total))
	w.PutWireError(resp.Err)
	w.PutBool(resp.Truncated)
	w.PutUint64(resp.Version)
	w.PutUint64(resp.LastSeq)
	w.PutUint32(uint32(len(resp.Items)))
	for i := range resp.Items {
		w.putKVItem(resp.Items[i])
	}
	return w.Buf, nil
}

// DecodeKVListPeekResp decodes KVListPeekResp from binary bytes.
func DecodeKVListPeekResp(b []byte) (KVListPeekResp, error) {
	r := NewBinReader(b)
	var resp KVListPeekResp
	var err error
	if resp.Err, err = r.GetWireError(); err != nil {
		return resp, err
	}
	if resp.Err.Code == WireErrNone {
		if resp.Truncated, err = r.GetBool(); err != nil {
			return resp, err
		}
		if resp.Version, err = r.GetUint64(); err != nil {
			return resp, err
		}
		if resp.LastSeq, err = r.GetUint64(); err != nil {
			return resp, err
		}
		n, err := r.GetUint32()
		if err != nil {
			return resp, err
		}
		if uint64(n) > uint64(r.Remaining()/KVListPeekItemWireOverhead) || n > math.MaxInt32 {
			return resp, fmt.Errorf("%w: implausible kv item count %d", ErrInvalidMessage, n)
		}
		if n > 0 {
			resp.Items = make([]kvstore.Item, n)
			for i := range n {
				if resp.Items[i], err = r.getKVItem(); err != nil {
					return resp, err
				}
			}
		}
	}
	if err := r.CheckDone(); err != nil {
		return resp, err
	}
	return resp, nil
}

// --- KVListRemove ---

// EncodeKVListRemoveReq encodes KVListRemoveReq to compact binary form.
func EncodeKVListRemoveReq(req KVListRemoveReq) ([]byte, error) {
	return AppendKVListRemoveReq(nil, req)
}

func AppendKVListRemoveReq(dst []byte, req KVListRemoveReq) ([]byte, error) {
	if err := ValidateKVKeyBounds(req.Key); err != nil {
		return nil, err
	}
	if len(req.IDs) > kvstore.MaxRemoveIDs {
		return nil, fmt.Errorf("cluster: kv list remove id count %d exceeds maximum %d: %w", len(req.IDs), kvstore.MaxRemoveIDs, statestore.ErrInvalidArg)
	}
	hint := KVClientHeaderSize + KVKeyWireSize(req.Key) + 5 + 16
	for _, id := range req.IDs {
		hint += 4 + len(id)
	}
	w := newBinWriterInto(dst, hint)
	w.putKVClientHeader(req.Header)
	w.putKVKey(req.Key)
	w.putStringSlice(req.IDs)
	w.PutInt64(int64(req.TTL))
	w.PutInt64(req.ExpiresAtMS)
	return w.Buf, nil
}

// DecodeKVListRemoveReq decodes KVListRemoveReq from binary bytes.
func DecodeKVListRemoveReq(b []byte) (KVListRemoveReq, error) {
	r := NewBinReader(b)
	var req KVListRemoveReq
	var err error
	if req.Header, err = r.getKVClientHeader(); err != nil {
		return req, err
	}
	if req.Key, err = r.getKVKey(); err != nil {
		return req, err
	}
	if req.IDs, err = r.getBoundedStringSlice(kvstore.MaxRemoveIDs); err != nil {
		return req, err
	}
	ttlNS, err := r.GetInt64()
	if err != nil {
		return req, err
	}
	req.TTL = time.Duration(ttlNS)
	if req.ExpiresAtMS, err = r.GetInt64(); err != nil {
		return req, err
	}
	if err := r.CheckDone(); err != nil {
		return req, err
	}
	return req, nil
}

// EncodeKVListRemoveResp encodes KVListRemoveResp to compact binary form.
func EncodeKVListRemoveResp(resp KVListRemoveResp) ([]byte, error) {
	w := NewBinWriter(WireErrHint(resp.Err))
	w.PutWireError(resp.Err)
	return w.Buf, nil
}

// DecodeKVListRemoveResp decodes KVListRemoveResp from binary bytes.
func DecodeKVListRemoveResp(b []byte) (KVListRemoveResp, error) {
	r := NewBinReader(b)
	var resp KVListRemoveResp
	var err error
	if resp.Err, err = r.GetWireError(); err != nil {
		return resp, err
	}
	if err := r.CheckDone(); err != nil {
		return resp, err
	}
	return resp, nil
}

// --- KVListClear ---

// EncodeKVListClearReq encodes KVListClearReq to compact binary form.
func EncodeKVListClearReq(req KVListClearReq) ([]byte, error) {
	return AppendKVListClearReq(nil, req)
}

func AppendKVListClearReq(dst []byte, req KVListClearReq) ([]byte, error) {
	if err := ValidateKVKeyBounds(req.Key); err != nil {
		return nil, err
	}
	w := newBinWriterInto(dst, KVClientHeaderSize+KVKeyWireSize(req.Key))
	w.putKVClientHeader(req.Header)
	w.putKVKey(req.Key)
	return w.Buf, nil
}

// DecodeKVListClearReq decodes KVListClearReq from binary bytes.
func DecodeKVListClearReq(b []byte) (KVListClearReq, error) {
	r := NewBinReader(b)
	var req KVListClearReq
	var err error
	if req.Header, err = r.getKVClientHeader(); err != nil {
		return req, err
	}
	if req.Key, err = r.getKVKey(); err != nil {
		return req, err
	}
	if err := r.CheckDone(); err != nil {
		return req, err
	}
	return req, nil
}

// EncodeKVListClearResp encodes KVListClearResp to compact binary form.
func EncodeKVListClearResp(resp KVListClearResp) ([]byte, error) {
	w := NewBinWriter(WireErrHint(resp.Err))
	w.PutWireError(resp.Err)
	return w.Buf, nil
}

// DecodeKVListClearResp decodes KVListClearResp from binary bytes.
func DecodeKVListClearResp(b []byte) (KVListClearResp, error) {
	r := NewBinReader(b)
	var resp KVListClearResp
	var err error
	if resp.Err, err = r.GetWireError(); err != nil {
		return resp, err
	}
	if err := r.CheckDone(); err != nil {
		return resp, err
	}
	return resp, nil
}

// --- KVListStat ---

// EncodeKVListStatReq encodes KVListStatReq to compact binary form.
func EncodeKVListStatReq(req KVListStatReq) ([]byte, error) {
	return AppendKVListStatReq(nil, req)
}

func AppendKVListStatReq(dst []byte, req KVListStatReq) ([]byte, error) {
	if err := ValidateKVKeyBounds(req.Key); err != nil {
		return nil, err
	}
	w := newBinWriterInto(dst, KVClientHeaderSize+KVKeyWireSize(req.Key))
	w.putKVClientHeader(req.Header)
	w.putKVKey(req.Key)
	return w.Buf, nil
}

// DecodeKVListStatReq decodes KVListStatReq from binary bytes.
func DecodeKVListStatReq(b []byte) (KVListStatReq, error) {
	r := NewBinReader(b)
	var req KVListStatReq
	var err error
	if req.Header, err = r.getKVClientHeader(); err != nil {
		return req, err
	}
	if req.Key, err = r.getKVKey(); err != nil {
		return req, err
	}
	if err := r.CheckDone(); err != nil {
		return req, err
	}
	return req, nil
}

// EncodeKVListStatResp encodes KVListStatResp to compact binary form.
func EncodeKVListStatResp(resp KVListStatResp) ([]byte, error) {
	hint := WireErrHint(resp.Err)
	if resp.Err.Code == WireErrNone {
		hint += kvListStatWireSize
	}
	w := NewBinWriter(hint)
	w.PutWireError(resp.Err)
	if resp.Err.Code == WireErrNone {
		w.putKVListStat(resp.Stat)
	}
	return w.Buf, nil
}

// DecodeKVListStatResp decodes KVListStatResp from binary bytes.
func DecodeKVListStatResp(b []byte) (KVListStatResp, error) {
	r := NewBinReader(b)
	var resp KVListStatResp
	var err error
	if resp.Err, err = r.GetWireError(); err != nil {
		return resp, err
	}
	if resp.Err.Code == WireErrNone {
		if resp.Stat, err = r.getKVListStat(); err != nil {
			return resp, err
		}
	}
	if err := r.CheckDone(); err != nil {
		return resp, err
	}
	return resp, nil
}

// --- KVRange ---

const (
	kvRangeReqFlagKeysOnly uint8 = 1 << 0
	kvRangeReqFlagReverse  uint8 = 1 << 1

	kvRangeRespFlagHasMore uint8 = 1 << 0

	kvRangeEntryMinWireSize = kvKeyFixedSize + KVMetaWireSize + 4
)

func (r *BinReader) getBoundedString(maxLen int, field string) (string, error) {
	n, err := r.GetUint32()
	if err != nil {
		return "", err
	}
	if uint64(n) > uint64(maxLen) {
		return "", fmt.Errorf("%w: %s len %d exceeds %d", ErrInvalidMessage, field, n, maxLen)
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

// EncodeKVRangeReq encodes KVRangeReq to compact binary form.
func EncodeKVRangeReq(req KVRangeReq) ([]byte, error) {
	return AppendKVRangeReq(nil, req)
}

func AppendKVRangeReq(dst []byte, req KVRangeReq) ([]byte, error) {
	if len(req.Namespace) > kvstore.MaxNamespaceLen || len(req.Directory) > kvstore.MaxDirectoryLen {
		return nil, fmt.Errorf("%w: kv range key part lengths ns=%d (max %d) dir=%d (max %d)",
			kvstore.ErrInvalidKey, len(req.Namespace), kvstore.MaxNamespaceLen, len(req.Directory), kvstore.MaxDirectoryLen)
	}
	if len(req.Prefix) > kvstore.MaxNameLen || len(req.Start) > kvstore.MaxNameLen ||
		len(req.End) > kvstore.MaxNameLen || len(req.After) > kvstore.MaxNameLen {
		return nil, fmt.Errorf("%w: kv range bound exceeds max name len %d", kvstore.ErrInvalidArg, kvstore.MaxNameLen)
	}
	hint := KVClientHeaderSize + 32 + 1 +
		4 + len(req.Namespace) +
		4 + len(req.Directory) +
		4 + len(req.Prefix) +
		4 + len(req.Start) +
		4 + len(req.End) +
		4 + len(req.After) +
		4 + 4 + 1
	w := newBinWriterInto(dst, hint)
	w.putKVClientHeader(req.Header)
	w.Buf = append(w.Buf, req.Tenant[:]...)
	w.PutUint8(uint8(req.Kind))
	w.PutString(req.Namespace)
	w.PutString(req.Directory)
	w.PutString(req.Prefix)
	w.PutString(req.Start)
	w.PutString(req.End)
	w.PutString(req.After)
	w.PutUint32(req.Limit)
	w.PutUint32(req.MaxBytes)
	var flags uint8
	if req.KeysOnly {
		flags |= kvRangeReqFlagKeysOnly
	}
	if req.Reverse {
		flags |= kvRangeReqFlagReverse
	}
	w.PutUint8(flags)
	return w.Buf, nil
}

// DecodeKVRangeReq decodes KVRangeReq from binary bytes.
func DecodeKVRangeReq(b []byte) (KVRangeReq, error) {
	r := NewBinReader(b)
	var req KVRangeReq
	var err error
	if req.Header, err = r.getKVClientHeader(); err != nil {
		return req, err
	}
	if r.Remaining() < 32 {
		return req, fmt.Errorf("%w: truncated kv range tenant", ErrInvalidMessage)
	}
	copy(req.Tenant[:], r.B[r.Off:r.Off+32])
	r.Off += 32

	kind, err := r.GetUint8()
	if err != nil {
		return req, err
	}
	req.Kind = kvstore.Kind(kind)

	if req.Namespace, err = r.getBoundedString(kvstore.MaxNamespaceLen, "kv range ns"); err != nil {
		return req, err
	}
	if req.Directory, err = r.getBoundedString(kvstore.MaxDirectoryLen, "kv range dir"); err != nil {
		return req, err
	}
	if req.Prefix, err = r.getBoundedString(kvstore.MaxNameLen, "kv range prefix"); err != nil {
		return req, err
	}
	if req.Start, err = r.getBoundedString(kvstore.MaxNameLen, "kv range start"); err != nil {
		return req, err
	}
	if req.End, err = r.getBoundedString(kvstore.MaxNameLen, "kv range end"); err != nil {
		return req, err
	}
	if req.After, err = r.getBoundedString(kvstore.MaxNameLen, "kv range after"); err != nil {
		return req, err
	}
	if req.Limit, err = r.GetUint32(); err != nil {
		return req, err
	}
	if req.MaxBytes, err = r.GetUint32(); err != nil {
		return req, err
	}
	flags, err := r.GetUint8()
	if err != nil {
		return req, err
	}
	req.KeysOnly = (flags & kvRangeReqFlagKeysOnly) != 0
	req.Reverse = (flags & kvRangeReqFlagReverse) != 0
	if err := r.CheckDone(); err != nil {
		return req, err
	}
	return req, nil
}

// EncodeKVRangeResp encodes KVRangeResp to compact binary form.
func EncodeKVRangeResp(resp KVRangeResp) ([]byte, error) {
	if resp.Err.Code != WireErrNone {
		w := NewBinWriter(WireErrHint(resp.Err))
		w.PutWireError(resp.Err)
		return w.Buf, nil
	}
	if len(resp.NextCursor) > kvstore.MaxNameLen {
		return nil, fmt.Errorf("%w: kv range next cursor len %d exceeds %d", ErrInvalidMessage, len(resp.NextCursor), kvstore.MaxNameLen)
	}
	if len(resp.Entries) > kvstore.MaxRangeLimit {
		return nil, fmt.Errorf("%w: kv range entry count %d exceeds %d", ErrInvalidMessage, len(resp.Entries), kvstore.MaxRangeLimit)
	}
	total := uint64(WireErrHint(resp.Err)) + 1 + 4 + uint64(len(resp.NextCursor)) + 4
	for i := range resp.Entries {
		if err := ValidateKVKeyBounds(resp.Entries[i].Key); err != nil {
			return nil, err
		}
		valLen := uint64(len(resp.Entries[i].Value))
		if valLen > math.MaxUint32 {
			return nil, fmt.Errorf("%w: kv range entry value length %d exceeds uint32", ErrInvalidMessage, len(resp.Entries[i].Value))
		}
		entryBytes := uint64(KVKeyWireSize(resp.Entries[i].Key)) + uint64(KVMetaWireSize) + 4 + valLen
		if entryBytes >= uint64(tcp.MaxBulkFrameBytes) || total >= uint64(tcp.MaxBulkFrameBytes)-entryBytes {
			return nil, fmt.Errorf("%w: kv range response exceeds maximum frame size %d: %w", ErrInvalidMessage, tcp.MaxBulkFrameBytes, tcp.ErrFrameTooLarge)
		}
		total += entryBytes
	}
	w := NewBinWriter(int(total))
	w.PutWireError(resp.Err)
	var flags uint8
	if resp.HasMore {
		flags |= kvRangeRespFlagHasMore
	}
	w.PutUint8(flags)
	w.PutString(resp.NextCursor)
	w.PutUint32(uint32(len(resp.Entries)))
	for i := range resp.Entries {
		w.putKVKey(resp.Entries[i].Key)
		w.putKVMeta(resp.Entries[i].Meta)
		w.PutBytes(resp.Entries[i].Value)
	}
	return w.Buf, nil
}

// DecodeKVRangeResp decodes KVRangeResp from binary bytes.
func DecodeKVRangeResp(b []byte) (KVRangeResp, error) {
	r := NewBinReader(b)
	var resp KVRangeResp
	var err error
	if resp.Err, err = r.GetWireError(); err != nil {
		return resp, err
	}
	if resp.Err.Code == WireErrNone {
		flags, err := r.GetUint8()
		if err != nil {
			return resp, err
		}
		resp.HasMore = (flags & kvRangeRespFlagHasMore) != 0
		if resp.NextCursor, err = r.getBoundedString(kvstore.MaxNameLen, "kv range next cursor"); err != nil {
			return resp, err
		}
		n, err := r.GetUint32()
		if err != nil {
			return resp, err
		}
		if n > kvstore.MaxRangeLimit {
			return resp, fmt.Errorf("%w: kv range entry count %d exceeds %d", ErrInvalidMessage, n, kvstore.MaxRangeLimit)
		}
		if uint64(n) > uint64(r.Remaining()/kvRangeEntryMinWireSize) {
			return resp, fmt.Errorf("%w: implausible kv range entry count %d", ErrInvalidMessage, n)
		}
		if n > 0 {
			resp.Entries = make([]kvstore.Entry, n)
			for i := range n {
				if resp.Entries[i].Key, err = r.getKVKey(); err != nil {
					return resp, err
				}
				if resp.Entries[i].Meta, err = r.getKVMeta(); err != nil {
					return resp, err
				}
				if resp.Entries[i].Value, err = r.GetBytes(); err != nil {
					return resp, err
				}
			}
		}
	}
	if err := r.CheckDone(); err != nil {
		return resp, err
	}
	return resp, nil
}
