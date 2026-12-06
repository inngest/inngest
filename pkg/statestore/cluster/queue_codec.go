package cluster

import (
	"fmt"
	"math"
	"time"

	stqueue "github.com/inngest/inngest/pkg/statestore/queue"
)

const (
	queueClientHeaderSize       = 20 // ShardID(4) + Epoch(8) + TableVersion(8)
	queuePointerKeyWireSize     = 84 // 4*16 (ScopePath) + BucketVer(4) + BucketID(8) + KeyHash(8)
	queueItemKeyWireSize        = 16
	queueClaimedItemMinWireSize = queuePointerKeyWireSize + 4 + queueItemKeyWireSize + 16 + 8 + 8 + 2 + 4 + 4 + 8 + 8 + 4 + 1 + 4 + 4 + 4 + 8 + 8
	queueAckLeaseMinWireSize    = queueItemKeyWireSize + 8 + 4 + 8
)

func (w *binWriter) putBytes16(b [16]byte) {
	w.buf = append(w.buf, b[:]...)
}

func (r *binReader) getBytes16() ([16]byte, error) {
	var out [16]byte
	if r.remaining() < 16 {
		return out, fmt.Errorf("%w: truncated 16-byte array", ErrInvalidMessage)
	}
	copy(out[:], r.b[r.off:r.off+16])
	r.off += 16
	return out, nil
}

func (w *binWriter) putPointerKey(p stqueue.PointerKey) {
	w.putBytes16(p.Scope.L1)
	w.putBytes16(p.Scope.L2)
	w.putBytes16(p.Scope.L3)
	w.putBytes16(p.Scope.L4)
	w.putUint32(p.BucketVer)
	w.putUint64(p.BucketID)
	w.putUint64(p.KeyHash)
}

func (r *binReader) getPointerKey() (stqueue.PointerKey, error) {
	var p stqueue.PointerKey
	if r.remaining() < queuePointerKeyWireSize {
		return p, fmt.Errorf("%w: truncated pointer key", ErrInvalidMessage)
	}
	var err error
	if p.Scope.L1, err = r.getBytes16(); err != nil {
		return p, err
	}
	if p.Scope.L2, err = r.getBytes16(); err != nil {
		return p, err
	}
	if p.Scope.L3, err = r.getBytes16(); err != nil {
		return p, err
	}
	if p.Scope.L4, err = r.getBytes16(); err != nil {
		return p, err
	}
	if p.BucketVer, err = r.getUint32(); err != nil {
		return p, err
	}
	if p.BucketID, err = r.getUint64(); err != nil {
		return p, err
	}
	if p.KeyHash, err = r.getUint64(); err != nil {
		return p, err
	}
	return p, nil
}

func (w *binWriter) putItemKey(k stqueue.ItemKey) {
	w.buf = append(w.buf, k[:]...)
}

func (r *binReader) getItemKey() (stqueue.ItemKey, error) {
	var k stqueue.ItemKey
	if r.remaining() < queueItemKeyWireSize {
		return k, fmt.Errorf("%w: truncated item key", ErrInvalidMessage)
	}
	copy(k[:], r.b[r.off:r.off+queueItemKeyWireSize])
	r.off += queueItemKeyWireSize
	return k, nil
}

func (w *binWriter) putOptPointerKey(p *stqueue.PointerKey) {
	if p == nil {
		w.putBool(false)
		return
	}
	w.putBool(true)
	w.putPointerKey(*p)
}

func (r *binReader) getOptPointerKey() (*stqueue.PointerKey, error) {
	has, err := r.getBool()
	if err != nil || !has {
		return nil, err
	}
	p, err := r.getPointerKey()
	if err != nil {
		return nil, err
	}
	return &p, nil
}

func (w *binWriter) putOptUint16(v *uint16) {
	if v == nil {
		w.putBool(false)
		return
	}
	w.putBool(true)
	w.putUint16(*v)
}

func (r *binReader) getOptUint16() (*uint16, error) {
	has, err := r.getBool()
	if err != nil || !has {
		return nil, err
	}
	v, err := r.getUint16()
	if err != nil {
		return nil, err
	}
	return &v, nil
}

func (w *binWriter) putOptUint32(v *uint32) {
	if v == nil {
		w.putBool(false)
		return
	}
	w.putBool(true)
	w.putUint32(*v)
}

func (r *binReader) getOptUint32() (*uint32, error) {
	has, err := r.getBool()
	if err != nil || !has {
		return nil, err
	}
	v, err := r.getUint32()
	if err != nil {
		return nil, err
	}
	return &v, nil
}

func (w *binWriter) putAckLeaseReq(a stqueue.AckLeaseReq) {
	w.putItemKey(a.ItemIDHash)
	w.putUint64(a.LeaseToken)
	w.putString(a.ClientID)
	w.putInt64(a.IdempotencyTTLMS)
}

func (r *binReader) getAckLeaseReq() (stqueue.AckLeaseReq, error) {
	var a stqueue.AckLeaseReq
	var err error
	if a.ItemIDHash, err = r.getItemKey(); err != nil {
		return a, err
	}
	if a.LeaseToken, err = r.getUint64(); err != nil {
		return a, err
	}
	if a.ClientID, err = r.getString(); err != nil {
		return a, err
	}
	if a.IdempotencyTTLMS, err = r.getInt64(); err != nil {
		return a, err
	}
	return a, nil
}

func (w *binWriter) putClaimedItem(it stqueue.ClaimedItem) {
	w.putPointerKey(it.Pointer)
	w.putBytes(it.ItemID)
	w.putItemKey(it.ItemIDHash)
	w.putBytes16(it.GroupID)
	w.putInt64(it.AtMS)
	w.putUint64(it.EnqueueLSN)
	w.putUint16(it.Flags)
	w.putBytes(it.ConstraintKeys)
	w.putBytes(it.Payload)
	w.putUint64(it.LeaseToken)
	w.putInt64(it.LeaseExpiresAtMS)
	w.putString(it.ClientID)
	w.putBool(it.Provisional)
	w.putUint32(it.Attempt)
	w.putUint32(it.ScavengeCount)
	w.putUint32(it.ProvisionalExpiries)
	w.putInt64(it.SystemLatencyMS)
	w.putInt64(it.SojournLatencyMS)
}

func (r *binReader) getClaimedItem() (stqueue.ClaimedItem, error) {
	var it stqueue.ClaimedItem
	var err error
	if it.Pointer, err = r.getPointerKey(); err != nil {
		return it, err
	}
	if it.ItemID, err = r.getBytes(); err != nil {
		return it, err
	}
	if it.ItemIDHash, err = r.getItemKey(); err != nil {
		return it, err
	}
	if it.GroupID, err = r.getBytes16(); err != nil {
		return it, err
	}
	if it.AtMS, err = r.getInt64(); err != nil {
		return it, err
	}
	if it.EnqueueLSN, err = r.getUint64(); err != nil {
		return it, err
	}
	if it.Flags, err = r.getUint16(); err != nil {
		return it, err
	}
	if it.ConstraintKeys, err = r.getBytes(); err != nil {
		return it, err
	}
	if it.Payload, err = r.getBytes(); err != nil {
		return it, err
	}
	if it.LeaseToken, err = r.getUint64(); err != nil {
		return it, err
	}
	if it.LeaseExpiresAtMS, err = r.getInt64(); err != nil {
		return it, err
	}
	if it.ClientID, err = r.getString(); err != nil {
		return it, err
	}
	if it.Provisional, err = r.getBool(); err != nil {
		return it, err
	}
	if it.Attempt, err = r.getUint32(); err != nil {
		return it, err
	}
	if it.ScavengeCount, err = r.getUint32(); err != nil {
		return it, err
	}
	if it.ProvisionalExpiries, err = r.getUint32(); err != nil {
		return it, err
	}
	if it.SystemLatencyMS, err = r.getInt64(); err != nil {
		return it, err
	}
	if it.SojournLatencyMS, err = r.getInt64(); err != nil {
		return it, err
	}
	return it, nil
}

// --- QueueEnqueue ---

// EncodeQueueEnqueueReq encodes QueueEnqueueReq to compact binary form.
func EncodeQueueEnqueueReq(req QueueEnqueueReq) ([]byte, error) {
	return appendQueueEnqueueReq(nil, req)
}

func appendQueueEnqueueReq(dst []byte, req QueueEnqueueReq) ([]byte, error) {
	if uint64(len(req.Req.ItemID)) > math.MaxUint32 ||
		uint64(len(req.Req.ConstraintKeys)) > math.MaxUint32 ||
		uint64(len(req.Req.Payload)) > math.MaxUint32 ||
		uint64(len(req.Req.KeySample)) > math.MaxUint32 {
		return nil, fmt.Errorf("%w: queue enqueue field exceeds uint32", ErrInvalidMessage)
	}
	hint := queueClientHeaderSize + queuePointerKeyWireSize +
		4 + len(req.Req.ItemID) +
		16 + 8 + 2 + 4 + 2 + 1 +
		4 + len(req.Req.ConstraintKeys) +
		4 + len(req.Req.Payload) +
		8 + 4 + len(req.Req.KeySample) +
		2 + 8 + 1
	w := newBinWriterInto(dst, hint)
	w.putClientHeader(req.Header)
	w.putPointerKey(req.Req.Pointer)
	w.putBytes(req.Req.ItemID)
	w.putBytes16(req.Req.GroupID)
	w.putInt64(req.Req.AtMS)
	w.putUint16(req.Req.Flags)
	w.putUint32(req.Req.Attempt)
	w.putUint16(req.Req.PointerFlags)
	w.putBool(req.Req.Sequential)
	w.putBytes(req.Req.ConstraintKeys)
	w.putBytes(req.Req.Payload)
	w.putUint64(req.Req.RawKeyHash)
	w.putBytes(req.Req.KeySample)
	w.putUint16(req.Req.PriorityHint)
	w.putUint64(req.Req.PriorityVersion)
	w.putUint8(req.Req.PriorityScopeLevel)
	return w.buf, nil
}

// DecodeQueueEnqueueReq decodes QueueEnqueueReq from binary bytes.
func DecodeQueueEnqueueReq(b []byte) (QueueEnqueueReq, error) {
	r := newBinReader(b)
	var req QueueEnqueueReq
	var err error
	if req.Header, err = r.getClientHeader(); err != nil {
		return req, err
	}
	if req.Req.Pointer, err = r.getPointerKey(); err != nil {
		return req, err
	}
	if req.Req.ItemID, err = r.getBytes(); err != nil {
		return req, err
	}
	if req.Req.GroupID, err = r.getBytes16(); err != nil {
		return req, err
	}
	if req.Req.AtMS, err = r.getInt64(); err != nil {
		return req, err
	}
	if req.Req.Flags, err = r.getUint16(); err != nil {
		return req, err
	}
	if req.Req.Attempt, err = r.getUint32(); err != nil {
		return req, err
	}
	if req.Req.PointerFlags, err = r.getUint16(); err != nil {
		return req, err
	}
	if req.Req.Sequential, err = r.getBool(); err != nil {
		return req, err
	}
	if req.Req.ConstraintKeys, err = r.getBytes(); err != nil {
		return req, err
	}
	if req.Req.Payload, err = r.getBytes(); err != nil {
		return req, err
	}
	if req.Req.RawKeyHash, err = r.getUint64(); err != nil {
		return req, err
	}
	if req.Req.KeySample, err = r.getBytes(); err != nil {
		return req, err
	}
	if req.Req.PriorityHint, err = r.getUint16(); err != nil {
		return req, err
	}
	if req.Req.PriorityVersion, err = r.getUint64(); err != nil {
		return req, err
	}
	if req.Req.PriorityScopeLevel, err = r.getUint8(); err != nil {
		return req, err
	}
	if err := r.checkDone(); err != nil {
		return req, err
	}
	return req, nil
}

// EncodeQueueEnqueueResp encodes QueueEnqueueResp to compact binary form.
// Per D7, ExistingGroupID and ItemIDHash are preserved even when Err.Code ==
// WireErrQueueDuplicateItem.
func EncodeQueueEnqueueResp(resp QueueEnqueueResp) ([]byte, error) {
	hint := wireErrHint(resp.Err)
	switch resp.Err.Code {
	case WireErrNone:
		hint += 8 + queueItemKeyWireSize
	case WireErrQueueDuplicateItem:
		hint += queueItemKeyWireSize + 16
	case WireErrQueueIdempotentDuplicate:
		hint += queueItemKeyWireSize
	}
	w := newBinWriter(hint)
	w.putWireError(resp.Err)
	switch resp.Err.Code {
	case WireErrNone:
		w.putUint64(resp.LSN)
		w.putItemKey(resp.ItemIDHash)
	case WireErrQueueDuplicateItem:
		w.putItemKey(resp.ItemIDHash)
		w.putBytes16(resp.ExistingGroupID)
	case WireErrQueueIdempotentDuplicate:
		w.putItemKey(resp.ItemIDHash)
	}
	return w.buf, nil
}

// DecodeQueueEnqueueResp decodes QueueEnqueueResp from binary bytes.
func DecodeQueueEnqueueResp(b []byte) (QueueEnqueueResp, error) {
	r := newBinReader(b)
	var resp QueueEnqueueResp
	var err error
	if resp.Err, err = r.getWireError(); err != nil {
		return resp, err
	}
	switch resp.Err.Code {
	case WireErrNone:
		if resp.LSN, err = r.getUint64(); err != nil {
			return resp, err
		}
		if resp.ItemIDHash, err = r.getItemKey(); err != nil {
			return resp, err
		}
	case WireErrQueueDuplicateItem:
		if resp.ItemIDHash, err = r.getItemKey(); err != nil {
			return resp, err
		}
		if resp.ExistingGroupID, err = r.getBytes16(); err != nil {
			return resp, err
		}
	case WireErrQueueIdempotentDuplicate:
		if resp.ItemIDHash, err = r.getItemKey(); err != nil {
			return resp, err
		}
	}
	if err := r.checkDone(); err != nil {
		return resp, err
	}
	return resp, nil
}

// --- QueueClaimBatch ---

// EncodeQueueClaimBatchReq encodes QueueClaimBatchReq to compact binary form.
func EncodeQueueClaimBatchReq(req QueueClaimBatchReq) ([]byte, error) {
	return appendQueueClaimBatchReq(nil, req)
}

func appendQueueClaimBatchReq(dst []byte, req QueueClaimBatchReq) ([]byte, error) {
	if uint64(len(req.Req.ClientID)) > math.MaxUint32 {
		return nil, fmt.Errorf("%w: queue claim batch ClientID exceeds uint32", ErrInvalidMessage)
	}
	hint := queueClientHeaderSize + queuePointerKeyWireSize + 8 + 8 + 8 + 1 + 1 + 16 + 4 + len(req.Req.ClientID)
	w := newBinWriterInto(dst, hint)
	w.putClientHeader(req.Header)
	w.putPointerKey(req.Req.Pointer)
	w.putInt64(int64(req.Req.MaxItems))
	w.putInt64(req.Req.LookaheadMS)
	w.putInt64(req.Req.LeaseTTLMS)
	w.putBool(req.Req.Provisional)
	w.putBool(req.Req.Sequential)
	w.putBytes16(req.Req.OwnerID)
	w.putString(req.Req.ClientID)
	return w.buf, nil
}

// DecodeQueueClaimBatchReq decodes QueueClaimBatchReq from binary bytes.
func DecodeQueueClaimBatchReq(b []byte) (QueueClaimBatchReq, error) {
	r := newBinReader(b)
	var req QueueClaimBatchReq
	var err error
	if req.Header, err = r.getClientHeader(); err != nil {
		return req, err
	}
	if req.Req.Pointer, err = r.getPointerKey(); err != nil {
		return req, err
	}
	maxItems, err := r.getInt64()
	if err != nil {
		return req, err
	}
	req.Req.MaxItems = int(maxItems)
	if req.Req.LookaheadMS, err = r.getInt64(); err != nil {
		return req, err
	}
	if req.Req.LeaseTTLMS, err = r.getInt64(); err != nil {
		return req, err
	}
	if req.Req.Provisional, err = r.getBool(); err != nil {
		return req, err
	}
	if req.Req.Sequential, err = r.getBool(); err != nil {
		return req, err
	}
	if req.Req.OwnerID, err = r.getBytes16(); err != nil {
		return req, err
	}
	if req.Req.ClientID, err = r.getString(); err != nil {
		return req, err
	}
	if err := r.checkDone(); err != nil {
		return req, err
	}
	return req, nil
}

// EncodeQueueClaimBatchResp encodes QueueClaimBatchResp to compact binary form.
func EncodeQueueClaimBatchResp(resp QueueClaimBatchResp) ([]byte, error) {
	if resp.Err.Code != WireErrNone {
		w := newBinWriter(wireErrHint(resp.Err))
		w.putWireError(resp.Err)
		return w.buf, nil
	}
	if uint64(len(resp.Resp.Items)) > math.MaxUint32 {
		return nil, fmt.Errorf("%w: queue claimed item count %d exceeds uint32", ErrInvalidMessage, len(resp.Resp.Items))
	}
	hint := wireErrHint(resp.Err) + 8 + 8 + 1 + 8 + 4
	for i := range resp.Resp.Items {
		it := &resp.Resp.Items[i]
		if uint64(len(it.ItemID)) > math.MaxUint32 ||
			uint64(len(it.ConstraintKeys)) > math.MaxUint32 ||
			uint64(len(it.Payload)) > math.MaxUint32 ||
			uint64(len(it.ClientID)) > math.MaxUint32 {
			return nil, fmt.Errorf("%w: queue claimed item field exceeds uint32", ErrInvalidMessage)
		}
		hint += queueClaimedItemMinWireSize + len(it.ItemID) + len(it.ConstraintKeys) + len(it.Payload) + len(it.ClientID)
	}
	w := newBinWriter(hint)
	w.putWireError(resp.Err)
	w.putInt64(resp.Resp.RemainingCount)
	w.putInt64(resp.Resp.NextAtMS)
	w.putBool(resp.Resp.Parked)
	w.putInt64(resp.Resp.WakeAtMS)
	w.putUint32(uint32(len(resp.Resp.Items)))
	for i := range resp.Resp.Items {
		w.putClaimedItem(resp.Resp.Items[i])
	}
	return w.buf, nil
}

// DecodeQueueClaimBatchResp decodes QueueClaimBatchResp from binary bytes.
func DecodeQueueClaimBatchResp(b []byte) (QueueClaimBatchResp, error) {
	r := newBinReader(b)
	var resp QueueClaimBatchResp
	var err error
	if resp.Err, err = r.getWireError(); err != nil {
		return resp, err
	}
	if resp.Err.Code == WireErrNone {
		if resp.Resp.RemainingCount, err = r.getInt64(); err != nil {
			return resp, err
		}
		if resp.Resp.NextAtMS, err = r.getInt64(); err != nil {
			return resp, err
		}
		if resp.Resp.Parked, err = r.getBool(); err != nil {
			return resp, err
		}
		if resp.Resp.WakeAtMS, err = r.getInt64(); err != nil {
			return resp, err
		}
		n, err := r.getUint32()
		if err != nil {
			return resp, err
		}
		if uint64(n) > uint64(r.remaining()/queueClaimedItemMinWireSize) || n > math.MaxInt32 {
			return resp, fmt.Errorf("%w: implausible queue claimed item count %d", ErrInvalidMessage, n)
		}
		if n > 0 {
			resp.Resp.Items = make([]stqueue.ClaimedItem, n)
			for i := range n {
				if resp.Resp.Items[i], err = r.getClaimedItem(); err != nil {
					return resp, err
				}
			}
		}
	}
	if err := r.checkDone(); err != nil {
		return resp, err
	}
	return resp, nil
}

// --- QueueClaimWork ---

// EncodeQueueClaimWorkReq encodes QueueClaimWorkReq to compact binary form,
// storing Req.MaxWait as MaxWaitMS (int64 milliseconds).
func EncodeQueueClaimWorkReq(req QueueClaimWorkReq) ([]byte, error) {
	return appendQueueClaimWorkReq(nil, req)
}

func appendQueueClaimWorkReq(dst []byte, req QueueClaimWorkReq) ([]byte, error) {
	if uint64(len(req.Req.ClientID)) > math.MaxUint32 {
		return nil, fmt.Errorf("%w: queue claim work ClientID exceeds uint32", ErrInvalidMessage)
	}
	hint := queueClientHeaderSize + 16 + 8 + 4 + len(req.Req.ClientID) + 8 + 8 + 1 + 8 + 8 + 4
	w := newBinWriterInto(dst, hint)
	w.putClientHeader(req.Header)
	w.putBytes16(req.Req.OwnerID)
	w.putUint64(req.Req.Seq)
	w.putString(req.Req.ClientID)
	w.putInt64(int64(req.Req.MaxItems))
	w.putInt64(req.Req.LeaseTTLMS)
	w.putBool(req.Req.Provisional)
	w.putInt64(req.Req.LookaheadMS)
	w.putInt64(req.Req.MaxWait.Milliseconds())
	w.putUint32(req.Req.ShardID)
	return w.buf, nil
}

// DecodeQueueClaimWorkReq decodes QueueClaimWorkReq from binary bytes.
func DecodeQueueClaimWorkReq(b []byte) (QueueClaimWorkReq, error) {
	r := newBinReader(b)
	var req QueueClaimWorkReq
	var err error
	if req.Header, err = r.getClientHeader(); err != nil {
		return req, err
	}
	if req.Req.OwnerID, err = r.getBytes16(); err != nil {
		return req, err
	}
	if req.Req.Seq, err = r.getUint64(); err != nil {
		return req, err
	}
	if req.Req.ClientID, err = r.getString(); err != nil {
		return req, err
	}
	maxItems, err := r.getInt64()
	if err != nil {
		return req, err
	}
	req.Req.MaxItems = int(maxItems)
	if req.Req.LeaseTTLMS, err = r.getInt64(); err != nil {
		return req, err
	}
	if req.Req.Provisional, err = r.getBool(); err != nil {
		return req, err
	}
	if req.Req.LookaheadMS, err = r.getInt64(); err != nil {
		return req, err
	}
	maxWaitMS, err := r.getInt64()
	if err != nil {
		return req, err
	}
	const maxDurationMS = math.MaxInt64 / int64(time.Millisecond)
	if maxWaitMS > maxDurationMS || maxWaitMS < -maxDurationMS {
		return req, fmt.Errorf("%w: queue claim work MaxWaitMS %d overflows duration", ErrInvalidMessage, maxWaitMS)
	}
	req.Req.MaxWait = time.Duration(maxWaitMS) * time.Millisecond
	if req.Req.ShardID, err = r.getUint32(); err != nil {
		return req, err
	}
	if err := r.checkDone(); err != nil {
		return req, err
	}
	return req, nil
}

// EncodeQueueClaimWorkResp encodes QueueClaimWorkResp to compact binary form.
func EncodeQueueClaimWorkResp(resp QueueClaimWorkResp) ([]byte, error) {
	if resp.Err.Code != WireErrNone {
		w := newBinWriter(wireErrHint(resp.Err))
		w.putWireError(resp.Err)
		return w.buf, nil
	}
	if uint64(len(resp.Resp.Items)) > math.MaxUint32 {
		return nil, fmt.Errorf("%w: queue claim work item count %d exceeds uint32", ErrInvalidMessage, len(resp.Resp.Items))
	}
	hint := wireErrHint(resp.Err) + queuePointerKeyWireSize + 8 + 8 + 2 + 4
	for i := range resp.Resp.Items {
		it := &resp.Resp.Items[i]
		if uint64(len(it.ItemID)) > math.MaxUint32 ||
			uint64(len(it.ConstraintKeys)) > math.MaxUint32 ||
			uint64(len(it.Payload)) > math.MaxUint32 ||
			uint64(len(it.ClientID)) > math.MaxUint32 {
			return nil, fmt.Errorf("%w: queue claimed item field exceeds uint32", ErrInvalidMessage)
		}
		hint += queueClaimedItemMinWireSize + len(it.ItemID) + len(it.ConstraintKeys) + len(it.Payload) + len(it.ClientID)
	}
	w := newBinWriter(hint)
	w.putWireError(resp.Err)
	w.putPointerKey(resp.Resp.Pointer)
	w.putInt64(resp.Resp.RemainingCount)
	w.putInt64(resp.Resp.NextAtMS)
	w.putUint16(resp.Resp.Priority)
	w.putUint32(uint32(len(resp.Resp.Items)))
	for i := range resp.Resp.Items {
		w.putClaimedItem(resp.Resp.Items[i])
	}
	return w.buf, nil
}

// DecodeQueueClaimWorkResp decodes QueueClaimWorkResp from binary bytes.
func DecodeQueueClaimWorkResp(b []byte) (QueueClaimWorkResp, error) {
	r := newBinReader(b)
	var resp QueueClaimWorkResp
	var err error
	if resp.Err, err = r.getWireError(); err != nil {
		return resp, err
	}
	if resp.Err.Code == WireErrNone {
		if resp.Resp.Pointer, err = r.getPointerKey(); err != nil {
			return resp, err
		}
		if resp.Resp.RemainingCount, err = r.getInt64(); err != nil {
			return resp, err
		}
		if resp.Resp.NextAtMS, err = r.getInt64(); err != nil {
			return resp, err
		}
		if resp.Resp.Priority, err = r.getUint16(); err != nil {
			return resp, err
		}
		n, err := r.getUint32()
		if err != nil {
			return resp, err
		}
		if uint64(n) > uint64(r.remaining()/queueClaimedItemMinWireSize) || n > math.MaxInt32 {
			return resp, fmt.Errorf("%w: implausible queue claim work item count %d", ErrInvalidMessage, n)
		}
		if n > 0 {
			resp.Resp.Items = make([]stqueue.ClaimedItem, n)
			for i := range n {
				if resp.Resp.Items[i], err = r.getClaimedItem(); err != nil {
					return resp, err
				}
			}
		}
	}
	if err := r.checkDone(); err != nil {
		return resp, err
	}
	return resp, nil
}

// --- QueueConfirmLease ---

// EncodeQueueConfirmLeaseReq encodes QueueConfirmLeaseReq to compact binary form.
func EncodeQueueConfirmLeaseReq(req QueueConfirmLeaseReq) ([]byte, error) {
	return appendQueueConfirmLeaseReq(nil, req)
}

func appendQueueConfirmLeaseReq(dst []byte, req QueueConfirmLeaseReq) ([]byte, error) {
	if uint64(len(req.Req.ClientID)) > math.MaxUint32 {
		return nil, fmt.Errorf("%w: queue confirm lease ClientID exceeds uint32", ErrInvalidMessage)
	}
	hint := queueClientHeaderSize + queueItemKeyWireSize + 8 + 8 + 4 + len(req.Req.ClientID)
	w := newBinWriterInto(dst, hint)
	w.putClientHeader(req.Header)
	w.putItemKey(req.Req.ItemIDHash)
	w.putUint64(req.Req.LeaseToken)
	w.putInt64(req.Req.LeaseTTLMS)
	w.putString(req.Req.ClientID)
	return w.buf, nil
}

// DecodeQueueConfirmLeaseReq decodes QueueConfirmLeaseReq from binary bytes.
func DecodeQueueConfirmLeaseReq(b []byte) (QueueConfirmLeaseReq, error) {
	r := newBinReader(b)
	var req QueueConfirmLeaseReq
	var err error
	if req.Header, err = r.getClientHeader(); err != nil {
		return req, err
	}
	if req.Req.ItemIDHash, err = r.getItemKey(); err != nil {
		return req, err
	}
	if req.Req.LeaseToken, err = r.getUint64(); err != nil {
		return req, err
	}
	if req.Req.LeaseTTLMS, err = r.getInt64(); err != nil {
		return req, err
	}
	if req.Req.ClientID, err = r.getString(); err != nil {
		return req, err
	}
	if err := r.checkDone(); err != nil {
		return req, err
	}
	return req, nil
}

// EncodeQueueConfirmLeaseResp encodes QueueConfirmLeaseResp to compact binary form.
func EncodeQueueConfirmLeaseResp(resp QueueConfirmLeaseResp) ([]byte, error) {
	hint := wireErrHint(resp.Err)
	if resp.Err.Code == WireErrNone {
		hint += 8
	}
	w := newBinWriter(hint)
	w.putWireError(resp.Err)
	if resp.Err.Code == WireErrNone {
		w.putInt64(resp.LeaseExpiresAtMS)
	}
	return w.buf, nil
}

// DecodeQueueConfirmLeaseResp decodes QueueConfirmLeaseResp from binary bytes.
func DecodeQueueConfirmLeaseResp(b []byte) (QueueConfirmLeaseResp, error) {
	r := newBinReader(b)
	var resp QueueConfirmLeaseResp
	var err error
	if resp.Err, err = r.getWireError(); err != nil {
		return resp, err
	}
	if resp.Err.Code == WireErrNone {
		if resp.LeaseExpiresAtMS, err = r.getInt64(); err != nil {
			return resp, err
		}
	}
	if err := r.checkDone(); err != nil {
		return resp, err
	}
	return resp, nil
}

// --- QueueExtendLease ---

// EncodeQueueExtendLeaseReq encodes QueueExtendLeaseReq to compact binary form.
func EncodeQueueExtendLeaseReq(req QueueExtendLeaseReq) ([]byte, error) {
	return appendQueueExtendLeaseReq(nil, req)
}

func appendQueueExtendLeaseReq(dst []byte, req QueueExtendLeaseReq) ([]byte, error) {
	if uint64(len(req.Req.ClientID)) > math.MaxUint32 {
		return nil, fmt.Errorf("%w: queue extend lease ClientID exceeds uint32", ErrInvalidMessage)
	}
	hint := queueClientHeaderSize + queueItemKeyWireSize + 8 + 8 + 1 + 4 + len(req.Req.ClientID)
	w := newBinWriterInto(dst, hint)
	w.putClientHeader(req.Header)
	w.putItemKey(req.Req.ItemIDHash)
	w.putUint64(req.Req.LeaseToken)
	w.putInt64(req.Req.NewLeaseTTLMS)
	w.putBool(req.Req.Confirm)
	w.putString(req.Req.ClientID)
	return w.buf, nil
}

// DecodeQueueExtendLeaseReq decodes QueueExtendLeaseReq from binary bytes.
func DecodeQueueExtendLeaseReq(b []byte) (QueueExtendLeaseReq, error) {
	r := newBinReader(b)
	var req QueueExtendLeaseReq
	var err error
	if req.Header, err = r.getClientHeader(); err != nil {
		return req, err
	}
	if req.Req.ItemIDHash, err = r.getItemKey(); err != nil {
		return req, err
	}
	if req.Req.LeaseToken, err = r.getUint64(); err != nil {
		return req, err
	}
	if req.Req.NewLeaseTTLMS, err = r.getInt64(); err != nil {
		return req, err
	}
	if req.Req.Confirm, err = r.getBool(); err != nil {
		return req, err
	}
	if req.Req.ClientID, err = r.getString(); err != nil {
		return req, err
	}
	if err := r.checkDone(); err != nil {
		return req, err
	}
	return req, nil
}

// EncodeQueueExtendLeaseResp encodes QueueExtendLeaseResp to compact binary form.
func EncodeQueueExtendLeaseResp(resp QueueExtendLeaseResp) ([]byte, error) {
	hint := wireErrHint(resp.Err)
	if resp.Err.Code == WireErrNone {
		hint += 8
	}
	w := newBinWriter(hint)
	w.putWireError(resp.Err)
	if resp.Err.Code == WireErrNone {
		w.putInt64(resp.LeaseExpiresAtMS)
	}
	return w.buf, nil
}

// DecodeQueueExtendLeaseResp decodes QueueExtendLeaseResp from binary bytes.
func DecodeQueueExtendLeaseResp(b []byte) (QueueExtendLeaseResp, error) {
	r := newBinReader(b)
	var resp QueueExtendLeaseResp
	var err error
	if resp.Err, err = r.getWireError(); err != nil {
		return resp, err
	}
	if resp.Err.Code == WireErrNone {
		if resp.LeaseExpiresAtMS, err = r.getInt64(); err != nil {
			return resp, err
		}
	}
	if err := r.checkDone(); err != nil {
		return resp, err
	}
	return resp, nil
}

// --- QueueAckLease ---

// EncodeQueueAckLeaseReq encodes QueueAckLeaseReq to compact binary form.
func EncodeQueueAckLeaseReq(req QueueAckLeaseReq) ([]byte, error) {
	return appendQueueAckLeaseReq(nil, req)
}

func appendQueueAckLeaseReq(dst []byte, req QueueAckLeaseReq) ([]byte, error) {
	if uint64(len(req.Req.ClientID)) > math.MaxUint32 {
		return nil, fmt.Errorf("%w: queue ack lease ClientID exceeds uint32", ErrInvalidMessage)
	}
	hint := queueClientHeaderSize + queueAckLeaseMinWireSize + len(req.Req.ClientID)
	w := newBinWriterInto(dst, hint)
	w.putClientHeader(req.Header)
	w.putAckLeaseReq(req.Req)
	return w.buf, nil
}

// DecodeQueueAckLeaseReq decodes QueueAckLeaseReq from binary bytes.
func DecodeQueueAckLeaseReq(b []byte) (QueueAckLeaseReq, error) {
	r := newBinReader(b)
	var req QueueAckLeaseReq
	var err error
	if req.Header, err = r.getClientHeader(); err != nil {
		return req, err
	}
	if req.Req, err = r.getAckLeaseReq(); err != nil {
		return req, err
	}
	if err := r.checkDone(); err != nil {
		return req, err
	}
	return req, nil
}

// EncodeQueueAckLeaseResp encodes QueueAckLeaseResp to compact binary form.
func EncodeQueueAckLeaseResp(resp QueueAckLeaseResp) ([]byte, error) {
	w := newBinWriter(wireErrHint(resp.Err))
	w.putWireError(resp.Err)
	return w.buf, nil
}

// DecodeQueueAckLeaseResp decodes QueueAckLeaseResp from binary bytes.
func DecodeQueueAckLeaseResp(b []byte) (QueueAckLeaseResp, error) {
	r := newBinReader(b)
	var resp QueueAckLeaseResp
	var err error
	if resp.Err, err = r.getWireError(); err != nil {
		return resp, err
	}
	if err := r.checkDone(); err != nil {
		return resp, err
	}
	return resp, nil
}

// --- QueueRequeue ---

// EncodeQueueRequeueReq encodes QueueRequeueReq to compact binary form.
func EncodeQueueRequeueReq(req QueueRequeueReq) ([]byte, error) {
	return appendQueueRequeueReq(nil, req)
}

func appendQueueRequeueReq(dst []byte, req QueueRequeueReq) ([]byte, error) {
	if uint64(len(req.Req.Payload)) > math.MaxUint32 || uint64(len(req.Req.ClientID)) > math.MaxUint32 {
		return nil, fmt.Errorf("%w: queue requeue field exceeds uint32", ErrInvalidMessage)
	}
	hint := queueClientHeaderSize + queueItemKeyWireSize + 8 + 8 + 1 + 1 + 1 + 1 + 4 + len(req.Req.Payload) + 4 + len(req.Req.ClientID)
	if req.Req.NewPointer != nil {
		hint += queuePointerKeyWireSize
	}
	if req.Req.Flags != nil {
		hint += 2
	}
	if req.Req.Attempt != nil {
		hint += 4
	}
	w := newBinWriterInto(dst, hint)
	w.putClientHeader(req.Header)
	w.putItemKey(req.Req.ItemIDHash)
	w.putUint64(req.Req.LeaseToken)
	w.putInt64(req.Req.NewAtMS)
	w.putOptPointerKey(req.Req.NewPointer)
	w.putOptUint16(req.Req.Flags)
	w.putOptUint32(req.Req.Attempt)
	w.putBool(req.Req.ReplacePayload)
	w.putBytes(req.Req.Payload)
	w.putString(req.Req.ClientID)
	return w.buf, nil
}

// DecodeQueueRequeueReq decodes QueueRequeueReq from binary bytes.
func DecodeQueueRequeueReq(b []byte) (QueueRequeueReq, error) {
	r := newBinReader(b)
	var req QueueRequeueReq
	var err error
	if req.Header, err = r.getClientHeader(); err != nil {
		return req, err
	}
	if req.Req.ItemIDHash, err = r.getItemKey(); err != nil {
		return req, err
	}
	if req.Req.LeaseToken, err = r.getUint64(); err != nil {
		return req, err
	}
	if req.Req.NewAtMS, err = r.getInt64(); err != nil {
		return req, err
	}
	if req.Req.NewPointer, err = r.getOptPointerKey(); err != nil {
		return req, err
	}
	if req.Req.Flags, err = r.getOptUint16(); err != nil {
		return req, err
	}
	if req.Req.Attempt, err = r.getOptUint32(); err != nil {
		return req, err
	}
	if req.Req.ReplacePayload, err = r.getBool(); err != nil {
		return req, err
	}
	if req.Req.Payload, err = r.getBytes(); err != nil {
		return req, err
	}
	if req.Req.ClientID, err = r.getString(); err != nil {
		return req, err
	}
	if err := r.checkDone(); err != nil {
		return req, err
	}
	return req, nil
}

// EncodeQueueRequeueResp encodes QueueRequeueResp to compact binary form.
func EncodeQueueRequeueResp(resp QueueRequeueResp) ([]byte, error) {
	w := newBinWriter(wireErrHint(resp.Err))
	w.putWireError(resp.Err)
	return w.buf, nil
}

// DecodeQueueRequeueResp decodes QueueRequeueResp from binary bytes.
func DecodeQueueRequeueResp(b []byte) (QueueRequeueResp, error) {
	r := newBinReader(b)
	var resp QueueRequeueResp
	var err error
	if resp.Err, err = r.getWireError(); err != nil {
		return resp, err
	}
	if err := r.checkDone(); err != nil {
		return resp, err
	}
	return resp, nil
}

// --- QueueUnclaimAndPark ---

// EncodeQueueUnclaimAndParkReq encodes QueueUnclaimAndParkReq to compact binary form.
func EncodeQueueUnclaimAndParkReq(req QueueUnclaimAndParkReq) ([]byte, error) {
	return appendQueueUnclaimAndParkReq(nil, req)
}

func appendQueueUnclaimAndParkReq(dst []byte, req QueueUnclaimAndParkReq) ([]byte, error) {
	if uint64(len(req.Req.Items)) > math.MaxUint32 || uint64(len(req.Req.ClientID)) > math.MaxUint32 {
		return nil, fmt.Errorf("%w: queue unclaim and park field exceeds uint32", ErrInvalidMessage)
	}
	hint := queueClientHeaderSize + queuePointerKeyWireSize + 4 + 8 + 8 + 8 + 4 + len(req.Req.ClientID)
	for i := range req.Req.Items {
		if uint64(len(req.Req.Items[i].ClientID)) > math.MaxUint32 {
			return nil, fmt.Errorf("%w: queue unclaim item ClientID exceeds uint32", ErrInvalidMessage)
		}
		hint += queueAckLeaseMinWireSize + len(req.Req.Items[i].ClientID)
	}
	w := newBinWriterInto(dst, hint)
	w.putClientHeader(req.Header)
	w.putPointerKey(req.Req.Pointer)
	w.putUint32(uint32(len(req.Req.Items)))
	for i := range req.Req.Items {
		w.putAckLeaseReq(req.Req.Items[i])
	}
	w.putInt64(req.Req.ParkWakeAtMS)
	w.putInt64(req.Req.ParkTTLMS)
	w.putInt64(req.Req.RequeueAtMS)
	w.putString(req.Req.ClientID)
	return w.buf, nil
}

// DecodeQueueUnclaimAndParkReq decodes QueueUnclaimAndParkReq from binary bytes.
func DecodeQueueUnclaimAndParkReq(b []byte) (QueueUnclaimAndParkReq, error) {
	r := newBinReader(b)
	var req QueueUnclaimAndParkReq
	var err error
	if req.Header, err = r.getClientHeader(); err != nil {
		return req, err
	}
	if req.Req.Pointer, err = r.getPointerKey(); err != nil {
		return req, err
	}
	n, err := r.getUint32()
	if err != nil {
		return req, err
	}
	if uint64(n) > uint64(r.remaining()/queueAckLeaseMinWireSize) || n > math.MaxInt32 {
		return req, fmt.Errorf("%w: implausible queue unclaim item count %d", ErrInvalidMessage, n)
	}
	if n > 0 {
		req.Req.Items = make([]stqueue.AckLeaseReq, n)
		for i := range n {
			if req.Req.Items[i], err = r.getAckLeaseReq(); err != nil {
				return req, err
			}
		}
	}
	if req.Req.ParkWakeAtMS, err = r.getInt64(); err != nil {
		return req, err
	}
	if req.Req.ParkTTLMS, err = r.getInt64(); err != nil {
		return req, err
	}
	if req.Req.RequeueAtMS, err = r.getInt64(); err != nil {
		return req, err
	}
	if req.Req.ClientID, err = r.getString(); err != nil {
		return req, err
	}
	if err := r.checkDone(); err != nil {
		return req, err
	}
	return req, nil
}

// EncodeQueueUnclaimAndParkResp encodes QueueUnclaimAndParkResp to compact binary form.
func EncodeQueueUnclaimAndParkResp(resp QueueUnclaimAndParkResp) ([]byte, error) {
	w := newBinWriter(wireErrHint(resp.Err))
	w.putWireError(resp.Err)
	return w.buf, nil
}

// DecodeQueueUnclaimAndParkResp decodes QueueUnclaimAndParkResp from binary bytes.
func DecodeQueueUnclaimAndParkResp(b []byte) (QueueUnclaimAndParkResp, error) {
	r := newBinReader(b)
	var resp QueueUnclaimAndParkResp
	var err error
	if resp.Err, err = r.getWireError(); err != nil {
		return resp, err
	}
	if err := r.checkDone(); err != nil {
		return resp, err
	}
	return resp, nil
}
