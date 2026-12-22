package cluster

import (
	"bytes"
	"encoding/binary"
	"fmt"
	"math"
	"time"

	"github.com/inngest/inngest/pkg/experimental/statestore/cluster/tcp"
	"github.com/inngest/inngest/pkg/experimental/statestore/latency"
	"github.com/inngest/inngest/pkg/experimental/statestore/partition"
	stqueue "github.com/inngest/inngest/pkg/experimental/statestore/queue"
	"github.com/inngest/inngest/pkg/experimental/statestore/queue/engine/cold"
)

const (
	queueClientHeaderSize            = 36 // ShardID(4) + Epoch(8) + TableVersion(8) + PartitionID(8) + OwnershipEpoch(8)
	queueScopePathWireSize           = 64 // 4*16
	queuePointerKeyWireSize          = 84 // 4*16 (ScopePath) + BucketVer(4) + BucketID(8) + KeyHash(8)
	queueItemKeyWireSize             = 16
	queueLogicalLeaseTokenWireSize   = stqueue.LogicalLeaseTokenWireSize
	queueClaimedItemMinWireSize      = queuePointerKeyWireSize + 4 + queueItemKeyWireSize + 16 + 8 + 8 + 2 + 4 + 4 + 8 + queueLogicalLeaseTokenWireSize + 8 + 4 + 1 + 4 + 4 + 4 + 8 + 8
	queueAckLeaseMinWireSize         = queueItemKeyWireSize + 8 + queueLogicalLeaseTokenWireSize + 4 + 8
	queueConfirmLeaseMinWireSize     = queueItemKeyWireSize + 8 + queueLogicalLeaseTokenWireSize + 8 + 4
	queueConfirmBatchItemMinWireSize = 2 + 8     // WireErrNone(2) + LeaseExpiresAtMS(8); error case is >= 2+4+4=10
	queueAckBatchItemMinWireSize     = 2         // WireErrNone(2)
	queueEnqueueBatchItemMinWireSize = 2 + 4 + 4 // smallest WireError entry (code+empty msg+empty data); WireErrNone is 2+8+16=26
	queueEnqueueReqMinWireSize       = queuePointerKeyWireSize + 4 + 16 + 8 + 2 + 4 + 2 + 1 + 4 + 4 + 8 + 4 + 2 + 8 + 1 + 16 + 1 + 1
	queueEnqueueRespWireSize         = 8 + queueItemKeyWireSize + 16
	queueColdLocHintWireSize         = 4 + 8 + 2 + 1 + 1
	queueGroupJobSummaryWireSize     = queueItemKeyWireSize + 16 + queuePointerKeyWireSize + 8 + 8 + 1 + 1 + 1 + queueColdLocHintWireSize
	queueTopKeyEntryMinWireSize      = 8 + 4 + 8 + 8
	queueStoredItemMinWireSize       = queuePointerKeyWireSize + 4 + queueItemKeyWireSize + 16 + 8 + 8 + 2 + 4 + 4 + 4 + 4 + 4 + 1 + 8 + queueLogicalLeaseTokenWireSize + 8 + 4 + 1 + 1
	queuePointerSummaryWireSize      = queuePointerKeyWireSize + 8*7 + 1 + 8 + 1 + 8 + 1 + 1
	queueReadyEventWireSize          = 1 + queuePointerKeyWireSize + 8*3 + 2 + 8 + 1 + 8
	queueBucketRankingMinWireSize    = queuePointerKeyWireSize + 8*5 + 1 + 8 + 8 + 8 + 4 + 8 + 8*3 + 1 + 4
	queueAccountTrafficWireSize      = 16 + 8*8 + 8*5
	queueEnvTrafficWireSize          = 32 + 8*8 + 8*5
	queueFunctionTrafficWireSize     = queueScopePathWireSize + 8*8 + 8*5
	queueHotKeyTrafficWireSize       = queuePointerKeyWireSize + 8*8 + 8*5
	queueClientTrafficMinWireSize    = 4 + 8*6 + 8*2
	queueLittlesLawWireSize          = queueScopePathWireSize + 8*11 + 8*14
	queueLatencyTag                  = 1
	queueLatencyHeaderWireSize       = 1 + 4 + 1 + 4
	queueHistogramWireSize           = 4*len(latency.Histogram{}.Bins) + 3*8
	queueScopeLatencyWireSize        = queueScopePathWireSize + 1 + 4*queueHistogramWireSize + 8
	queueClientDeathEntryMinWireSize = 4 + 8*5

	queuePeekPointerRespHeaderBytes   = 2 + 1 + 4      // WireErrNone(2) + Truncated(1) + Count(4)
	queueListPointersRespHeaderBytes  = 2 + 1 + 4      // WireErrNone(2) + Truncated(1) + Count(4)
	queueReadyPointersRespHeaderBytes = 2 + 1 + 4      // WireErrNone(2) + Truncated(1) + Count(4)
	queueItemsByGroupRespHeaderBytes  = 2 + 16 + 1 + 4 // WireErrNone(2) + GroupID(16) + Truncated(1) + Count(4)

	// bit flags packed into the trailing enqueue flags byte on the wire.
	// bit 0 preserves backwards compatibility with the previous TrackSingleton bool byte.
	queueEnqueueFlagTrackSingleton  uint8 = 1 << 0
	queueEnqueueFlagFinalizeOnEmpty uint8 = 1 << 1

	// optional trailing extension block tag for QueueClaimBatchResp.
	// emitted only when RetrySelection is true so default responses remain
	// bit-for-bit identical to legacy frames; older peers skip via checkDone().
	queueClaimBatchRespExtTag uint8 = 1
)

func (w *binWriter) putQueueClientHeader(h ClientHeader) {
	w.putUint32(h.ShardID)
	w.putUint64(h.Epoch)
	w.putUint64(h.TableVersion)
	w.putUint64(uint64(h.PartitionID))
	w.putUint64(uint64(h.OwnershipEpoch))
}

func (r *binReader) getQueueClientHeader() (ClientHeader, error) {
	var h ClientHeader
	var err error
	if h.ShardID, err = r.getUint32(); err != nil {
		return h, err
	}
	if h.Epoch, err = r.getUint64(); err != nil {
		return h, err
	}
	if h.TableVersion, err = r.getUint64(); err != nil {
		return h, err
	}
	pid, err := r.getUint64()
	if err != nil {
		return h, err
	}
	h.PartitionID = partition.PartitionID(pid)
	ep, err := r.getUint64()
	if err != nil {
		return h, err
	}
	h.OwnershipEpoch = partition.OwnershipEpoch(ep)
	return h, nil
}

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

func validateLogicalLeaseTokenWire(tok stqueue.LogicalLeaseToken) error {
	if tok.PartitionID > stqueue.MaxLogicalLeasePartitionID {
		return fmt.Errorf("%w: logical lease token PartitionID %d exceeds uint32", ErrInvalidMessage, tok.PartitionID)
	}
	if tok.OwnershipEpoch > stqueue.MaxLogicalLeaseOwnershipEpoch {
		return fmt.Errorf("%w: logical lease token OwnershipEpoch %d exceeds uint32", ErrInvalidMessage, tok.OwnershipEpoch)
	}
	return nil
}

func (w *binWriter) putLogicalLeaseToken(tok stqueue.LogicalLeaseToken) {
	var raw [queueLogicalLeaseTokenWireSize]byte
	if tok != (stqueue.LogicalLeaseToken{}) {
		binary.BigEndian.PutUint32(raw[0:4], uint32(tok.PartitionID))
		binary.BigEndian.PutUint32(raw[4:8], uint32(tok.OwnershipEpoch))
		binary.BigEndian.PutUint64(raw[8:16], tok.Token)
	}
	w.buf = append(w.buf, raw[:]...)
}

func (r *binReader) getLogicalLeaseToken() (stqueue.LogicalLeaseToken, error) {
	if r.remaining() < queueLogicalLeaseTokenWireSize {
		return stqueue.LogicalLeaseToken{}, fmt.Errorf("%w: truncated logical lease token", ErrInvalidMessage)
	}
	b := r.b[r.off : r.off+queueLogicalLeaseTokenWireSize]
	r.off += queueLogicalLeaseTokenWireSize
	var zero [queueLogicalLeaseTokenWireSize]byte
	if bytes.Equal(b, zero[:]) {
		return stqueue.LogicalLeaseToken{}, nil
	}
	return stqueue.LogicalLeaseToken{
		PartitionID:    partition.PartitionID(binary.BigEndian.Uint32(b[0:4])),
		OwnershipEpoch: partition.OwnershipEpoch(binary.BigEndian.Uint32(b[4:8])),
		Token:          binary.BigEndian.Uint64(b[8:16]),
	}, nil
}

func (w *binWriter) putAckLeaseReq(a stqueue.AckLeaseReq) {
	w.putItemKey(a.ItemIDHash)
	w.putUint64(a.LeaseToken)
	w.putLogicalLeaseToken(a.LogicalToken)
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
	if a.LogicalToken, err = r.getLogicalLeaseToken(); err != nil {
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
	w.putLogicalLeaseToken(it.LogicalToken)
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
	if it.LogicalToken, err = r.getLogicalLeaseToken(); err != nil {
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
	if err := validateEnqueueReqFields(&req.Req); err != nil {
		return nil, err
	}
	hint := queueClientHeaderSize + enqueueReqWireSize(&req.Req)
	w := newBinWriterInto(dst, hint)
	w.putQueueClientHeader(req.Header)
	w.putEnqueueReq(req.Req)
	return w.buf, nil
}

// DecodeQueueEnqueueReq decodes QueueEnqueueReq from binary bytes.
func DecodeQueueEnqueueReq(b []byte) (QueueEnqueueReq, error) {
	return decodeQueueEnqueueReq(b, false)
}

// decodeQueueEnqueueReqBorrowed decodes QueueEnqueueReq while borrowing ItemID,
// ConstraintKeys, Payload, and KeySample directly from b. Callers must not
// retain those slices after b is reused or released.
func decodeQueueEnqueueReqBorrowed(b []byte) (QueueEnqueueReq, error) {
	return decodeQueueEnqueueReq(b, true)
}

func decodeQueueEnqueueReq(b []byte, borrow bool) (QueueEnqueueReq, error) {
	r := newBinReader(b)
	var req QueueEnqueueReq
	var err error
	if req.Header, err = r.getQueueClientHeader(); err != nil {
		return req, err
	}
	if req.Req, err = r.getEnqueueReqWithBorrow(borrow); err != nil {
		return req, err
	}
	if err := r.checkDone(); err != nil {
		return req, err
	}
	return req, nil
}

// EncodeQueueEnqueueResp encodes QueueEnqueueResp to compact binary form.
// ExistingGroupID and ItemIDHash are preserved even when Err.Code ==
// WireErrQueueDuplicateItem.
func EncodeQueueEnqueueResp(resp QueueEnqueueResp) ([]byte, error) {
	return appendQueueEnqueueResp(nil, resp)
}

func queueEnqueueRespHint(resp *QueueEnqueueResp) int {
	hint := wireErrHint(resp.Err)
	switch resp.Err.Code {
	case WireErrNone:
		hint += 8 + queueItemKeyWireSize
	case WireErrQueueDuplicateItem:
		hint += queueItemKeyWireSize + 16
	case WireErrQueueIdempotentDuplicate:
		hint += queueItemKeyWireSize
	}
	return hint
}

func appendQueueEnqueueResp(dst []byte, resp QueueEnqueueResp) ([]byte, error) {
	w := newBinWriterInto(dst, queueEnqueueRespHint(&resp))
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

func encodeQueueEnqueueRespMaybePooled(poolResp bool, resp QueueEnqueueResp) ([]byte, *[]byte, error) {
	if !poolResp {
		b, err := appendQueueEnqueueResp(nil, resp)
		return b, nil, err
	}
	bp := acquireBinBuf(queueEnqueueRespHint(&resp))
	b, err := appendQueueEnqueueResp((*bp)[:0], resp)
	if err != nil {
		releaseBinBuf(bp)
		return nil, nil, err
	}
	*bp = b
	return b, bp, nil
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
	w.putQueueClientHeader(req.Header)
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
	if req.Header, err = r.getQueueClientHeader(); err != nil {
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
	return appendQueueClaimBatchResp(nil, resp)
}

func queueClaimBatchRespHint(resp *QueueClaimBatchResp) (int, error) {
	if resp.Err.Code != WireErrNone {
		return wireErrHint(resp.Err), nil
	}
	if uint64(len(resp.Resp.Items)) > math.MaxUint32 {
		return 0, fmt.Errorf("%w: queue claimed item count %d exceeds uint32", ErrInvalidMessage, len(resp.Resp.Items))
	}
	hint := wireErrHint(resp.Err) + 8 + 8 + 1 + 8 + 4
	for i := range resp.Resp.Items {
		it := &resp.Resp.Items[i]
		if uint64(len(it.ItemID)) > math.MaxUint32 ||
			uint64(len(it.ConstraintKeys)) > math.MaxUint32 ||
			uint64(len(it.Payload)) > math.MaxUint32 ||
			uint64(len(it.ClientID)) > math.MaxUint32 {
			return 0, fmt.Errorf("%w: queue claimed item field exceeds uint32", ErrInvalidMessage)
		}
		if err := validateLogicalLeaseTokenWire(it.LogicalToken); err != nil {
			return 0, err
		}
		hint += queueClaimedItemMinWireSize + len(it.ItemID) + len(it.ConstraintKeys) + len(it.Payload) + len(it.ClientID)
	}
	if resp.Resp.RetrySelection {
		hint += 1 + 4 + 1
	}
	return hint, nil
}

func appendQueueClaimBatchResp(dst []byte, resp QueueClaimBatchResp) ([]byte, error) {
	hint, err := queueClaimBatchRespHint(&resp)
	if err != nil {
		return nil, err
	}
	return appendQueueClaimBatchRespWithHint(dst, resp, hint), nil
}

func appendQueueClaimBatchRespWithHint(dst []byte, resp QueueClaimBatchResp, hint int) []byte {
	w := newBinWriterInto(dst, hint)
	w.putWireError(resp.Err)
	if resp.Err.Code != WireErrNone {
		return w.buf
	}
	w.putInt64(resp.Resp.RemainingCount)
	w.putInt64(resp.Resp.NextAtMS)
	w.putBool(resp.Resp.Parked)
	w.putInt64(resp.Resp.WakeAtMS)
	w.putUint32(uint32(len(resp.Resp.Items)))
	for i := range resp.Resp.Items {
		w.putClaimedItem(resp.Resp.Items[i])
	}
	if resp.Resp.RetrySelection {
		w.putUint8(queueClaimBatchRespExtTag)
		w.putExtension(func(ew *binWriter) {
			ew.putBool(resp.Resp.RetrySelection)
		})
	}
	return w.buf
}

func encodeQueueClaimBatchRespMaybePooled(poolResp bool, resp QueueClaimBatchResp) ([]byte, *[]byte, error) {
	hint, err := queueClaimBatchRespHint(&resp)
	if err != nil {
		return nil, nil, err
	}
	if !poolResp {
		return appendQueueClaimBatchRespWithHint(nil, resp, hint), nil, nil
	}
	bp := acquireBinBuf(hint)
	b := appendQueueClaimBatchRespWithHint((*bp)[:0], resp, hint)
	*bp = b
	return b, bp, nil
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
		if r.remaining() > 0 && r.b[r.off] == queueClaimBatchRespExtTag {
			r.off++
			if r.remaining() == 0 {
				return resp, fmt.Errorf("%w: truncated queue claim batch extension", ErrInvalidMessage)
			}
			ext, ok, err := r.readExtension()
			if err != nil {
				return resp, err
			}
			if ok {
				if resp.Resp.RetrySelection, err = ext.getBool(); err != nil {
					return resp, err
				}
				if err := ext.checkDone(); err != nil {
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
	w.putQueueClientHeader(req.Header)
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
	if req.Header, err = r.getQueueClientHeader(); err != nil {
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
	return appendQueueClaimWorkResp(nil, resp)
}

func queueClaimWorkRespHint(resp *QueueClaimWorkResp) (int, error) {
	if resp.Err.Code != WireErrNone {
		return wireErrHint(resp.Err), nil
	}
	if uint64(len(resp.Resp.Items)) > math.MaxUint32 {
		return 0, fmt.Errorf("%w: queue claim work item count %d exceeds uint32", ErrInvalidMessage, len(resp.Resp.Items))
	}
	hint := wireErrHint(resp.Err) + queuePointerKeyWireSize + 8 + 8 + 2 + 4
	for i := range resp.Resp.Items {
		it := &resp.Resp.Items[i]
		if uint64(len(it.ItemID)) > math.MaxUint32 ||
			uint64(len(it.ConstraintKeys)) > math.MaxUint32 ||
			uint64(len(it.Payload)) > math.MaxUint32 ||
			uint64(len(it.ClientID)) > math.MaxUint32 {
			return 0, fmt.Errorf("%w: queue claimed item field exceeds uint32", ErrInvalidMessage)
		}
		if err := validateLogicalLeaseTokenWire(it.LogicalToken); err != nil {
			return 0, err
		}
		hint += queueClaimedItemMinWireSize + len(it.ItemID) + len(it.ConstraintKeys) + len(it.Payload) + len(it.ClientID)
	}
	return hint, nil
}

func appendQueueClaimWorkResp(dst []byte, resp QueueClaimWorkResp) ([]byte, error) {
	hint, err := queueClaimWorkRespHint(&resp)
	if err != nil {
		return nil, err
	}
	return appendQueueClaimWorkRespWithHint(dst, resp, hint), nil
}

func appendQueueClaimWorkRespWithHint(dst []byte, resp QueueClaimWorkResp, hint int) []byte {
	w := newBinWriterInto(dst, hint)
	w.putWireError(resp.Err)
	if resp.Err.Code != WireErrNone {
		return w.buf
	}
	w.putPointerKey(resp.Resp.Pointer)
	w.putInt64(resp.Resp.RemainingCount)
	w.putInt64(resp.Resp.NextAtMS)
	w.putUint16(resp.Resp.Priority)
	w.putUint32(uint32(len(resp.Resp.Items)))
	for i := range resp.Resp.Items {
		w.putClaimedItem(resp.Resp.Items[i])
	}
	return w.buf
}

func encodeQueueClaimWorkRespMaybePooled(poolResp bool, resp QueueClaimWorkResp) ([]byte, *[]byte, error) {
	hint, err := queueClaimWorkRespHint(&resp)
	if err != nil {
		return nil, nil, err
	}
	if !poolResp {
		return appendQueueClaimWorkRespWithHint(nil, resp, hint), nil, nil
	}
	bp := acquireBinBuf(hint)
	b := appendQueueClaimWorkRespWithHint((*bp)[:0], resp, hint)
	*bp = b
	return b, bp, nil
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
	if err := validateLogicalLeaseTokenWire(req.Req.LogicalToken); err != nil {
		return nil, err
	}
	hint := queueClientHeaderSize + queueConfirmLeaseMinWireSize + len(req.Req.ClientID)
	w := newBinWriterInto(dst, hint)
	w.putQueueClientHeader(req.Header)
	w.putItemKey(req.Req.ItemIDHash)
	w.putUint64(req.Req.LeaseToken)
	w.putLogicalLeaseToken(req.Req.LogicalToken)
	w.putInt64(req.Req.LeaseTTLMS)
	w.putString(req.Req.ClientID)
	return w.buf, nil
}

// DecodeQueueConfirmLeaseReq decodes QueueConfirmLeaseReq from binary bytes.
func DecodeQueueConfirmLeaseReq(b []byte) (QueueConfirmLeaseReq, error) {
	r := newBinReader(b)
	var req QueueConfirmLeaseReq
	var err error
	if req.Header, err = r.getQueueClientHeader(); err != nil {
		return req, err
	}
	if req.Req.ItemIDHash, err = r.getItemKey(); err != nil {
		return req, err
	}
	if req.Req.LeaseToken, err = r.getUint64(); err != nil {
		return req, err
	}
	if req.Req.LogicalToken, err = r.getLogicalLeaseToken(); err != nil {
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
	return appendQueueConfirmLeaseResp(nil, resp)
}

func queueConfirmLeaseRespHint(resp *QueueConfirmLeaseResp) int {
	hint := wireErrHint(resp.Err)
	if resp.Err.Code == WireErrNone {
		hint += 8
	}
	return hint
}

func appendQueueConfirmLeaseResp(dst []byte, resp QueueConfirmLeaseResp) ([]byte, error) {
	w := newBinWriterInto(dst, queueConfirmLeaseRespHint(&resp))
	w.putWireError(resp.Err)
	if resp.Err.Code == WireErrNone {
		w.putInt64(resp.LeaseExpiresAtMS)
	}
	return w.buf, nil
}

func encodeQueueConfirmLeaseRespMaybePooled(poolResp bool, resp QueueConfirmLeaseResp) ([]byte, *[]byte, error) {
	if !poolResp {
		b, err := appendQueueConfirmLeaseResp(nil, resp)
		return b, nil, err
	}
	bp := acquireBinBuf(queueConfirmLeaseRespHint(&resp))
	b, err := appendQueueConfirmLeaseResp((*bp)[:0], resp)
	if err != nil {
		releaseBinBuf(bp)
		return nil, nil, err
	}
	*bp = b
	return b, bp, nil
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
	if err := validateLogicalLeaseTokenWire(req.Req.LogicalToken); err != nil {
		return nil, err
	}
	hint := queueClientHeaderSize + queueItemKeyWireSize + 8 + queueLogicalLeaseTokenWireSize + 8 + 1 + 4 + len(req.Req.ClientID)
	w := newBinWriterInto(dst, hint)
	w.putQueueClientHeader(req.Header)
	w.putItemKey(req.Req.ItemIDHash)
	w.putUint64(req.Req.LeaseToken)
	w.putLogicalLeaseToken(req.Req.LogicalToken)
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
	if req.Header, err = r.getQueueClientHeader(); err != nil {
		return req, err
	}
	if req.Req.ItemIDHash, err = r.getItemKey(); err != nil {
		return req, err
	}
	if req.Req.LeaseToken, err = r.getUint64(); err != nil {
		return req, err
	}
	if req.Req.LogicalToken, err = r.getLogicalLeaseToken(); err != nil {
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
	return appendQueueExtendLeaseResp(nil, resp)
}

func queueExtendLeaseRespHint(resp *QueueExtendLeaseResp) int {
	hint := wireErrHint(resp.Err)
	if resp.Err.Code == WireErrNone {
		hint += 8
	}
	return hint
}

func appendQueueExtendLeaseResp(dst []byte, resp QueueExtendLeaseResp) ([]byte, error) {
	w := newBinWriterInto(dst, queueExtendLeaseRespHint(&resp))
	w.putWireError(resp.Err)
	if resp.Err.Code == WireErrNone {
		w.putInt64(resp.LeaseExpiresAtMS)
	}
	return w.buf, nil
}

func encodeQueueExtendLeaseRespMaybePooled(poolResp bool, resp QueueExtendLeaseResp) ([]byte, *[]byte, error) {
	if !poolResp {
		b, err := appendQueueExtendLeaseResp(nil, resp)
		return b, nil, err
	}
	bp := acquireBinBuf(queueExtendLeaseRespHint(&resp))
	b, err := appendQueueExtendLeaseResp((*bp)[:0], resp)
	if err != nil {
		releaseBinBuf(bp)
		return nil, nil, err
	}
	*bp = b
	return b, bp, nil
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
	if err := validateLogicalLeaseTokenWire(req.Req.LogicalToken); err != nil {
		return nil, err
	}
	hint := queueClientHeaderSize + queueAckLeaseMinWireSize + len(req.Req.ClientID)
	w := newBinWriterInto(dst, hint)
	w.putQueueClientHeader(req.Header)
	w.putAckLeaseReq(req.Req)
	return w.buf, nil
}

// DecodeQueueAckLeaseReq decodes QueueAckLeaseReq from binary bytes.
func DecodeQueueAckLeaseReq(b []byte) (QueueAckLeaseReq, error) {
	r := newBinReader(b)
	var req QueueAckLeaseReq
	var err error
	if req.Header, err = r.getQueueClientHeader(); err != nil {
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
	return appendQueueAckLeaseResp(nil, resp)
}

func appendQueueAckLeaseResp(dst []byte, resp QueueAckLeaseResp) ([]byte, error) {
	w := newBinWriterInto(dst, wireErrHint(resp.Err))
	w.putWireError(resp.Err)
	return w.buf, nil
}

func encodeQueueAckLeaseRespMaybePooled(poolResp bool, resp QueueAckLeaseResp) ([]byte, *[]byte, error) {
	if !poolResp {
		b, err := appendQueueAckLeaseResp(nil, resp)
		return b, nil, err
	}
	bp := acquireBinBuf(wireErrHint(resp.Err))
	b, err := appendQueueAckLeaseResp((*bp)[:0], resp)
	if err != nil {
		releaseBinBuf(bp)
		return nil, nil, err
	}
	*bp = b
	return b, bp, nil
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
	if err := validateLogicalLeaseTokenWire(req.Req.LogicalToken); err != nil {
		return nil, err
	}
	hint := queueClientHeaderSize + queueItemKeyWireSize + 8 + queueLogicalLeaseTokenWireSize + 8 + 1 + 1 + 1 + 1 + 4 + len(req.Req.Payload) + 4 + len(req.Req.ClientID)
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
	w.putQueueClientHeader(req.Header)
	w.putItemKey(req.Req.ItemIDHash)
	w.putUint64(req.Req.LeaseToken)
	w.putLogicalLeaseToken(req.Req.LogicalToken)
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
	return decodeQueueRequeueReq(b, false)
}

// decodeQueueRequeueReqBorrowed decodes QueueRequeueReq while borrowing
// req.Req.Payload directly from b. Callers must not retain Payload after b is
// reused or released.
func decodeQueueRequeueReqBorrowed(b []byte) (QueueRequeueReq, error) {
	return decodeQueueRequeueReq(b, true)
}

func decodeQueueRequeueReq(b []byte, borrow bool) (QueueRequeueReq, error) {
	r := newBinReader(b)
	var req QueueRequeueReq
	var err error
	if req.Header, err = r.getQueueClientHeader(); err != nil {
		return req, err
	}
	if req.Req.ItemIDHash, err = r.getItemKey(); err != nil {
		return req, err
	}
	if req.Req.LeaseToken, err = r.getUint64(); err != nil {
		return req, err
	}
	if req.Req.LogicalToken, err = r.getLogicalLeaseToken(); err != nil {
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
	if borrow {
		if req.Req.Payload, err = r.getBytesBorrowed(); err != nil {
			return req, err
		}
	} else {
		if req.Req.Payload, err = r.getBytes(); err != nil {
			return req, err
		}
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
	return appendQueueRequeueResp(nil, resp)
}

func appendQueueRequeueResp(dst []byte, resp QueueRequeueResp) ([]byte, error) {
	w := newBinWriterInto(dst, wireErrHint(resp.Err))
	w.putWireError(resp.Err)
	return w.buf, nil
}

func encodeQueueRequeueRespMaybePooled(poolResp bool, resp QueueRequeueResp) ([]byte, *[]byte, error) {
	if !poolResp {
		b, err := appendQueueRequeueResp(nil, resp)
		return b, nil, err
	}
	bp := acquireBinBuf(wireErrHint(resp.Err))
	b, err := appendQueueRequeueResp((*bp)[:0], resp)
	if err != nil {
		releaseBinBuf(bp)
		return nil, nil, err
	}
	*bp = b
	return b, bp, nil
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
		if err := validateLogicalLeaseTokenWire(req.Req.Items[i].LogicalToken); err != nil {
			return nil, err
		}
		hint += queueAckLeaseMinWireSize + len(req.Req.Items[i].ClientID)
	}
	w := newBinWriterInto(dst, hint)
	w.putQueueClientHeader(req.Header)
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
	if req.Header, err = r.getQueueClientHeader(); err != nil {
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

// --- Shared Extended Queue Codec Helpers ---

func (w *binWriter) putFloat64(v float64) {
	w.putUint64(math.Float64bits(v))
}

func (r *binReader) getFloat64() (float64, error) {
	bits, err := r.getUint64()
	if err != nil {
		return 0, err
	}
	return math.Float64frombits(bits), nil
}

func (w *binWriter) putScopePath(s stqueue.ScopePath) {
	w.putBytes16(s.L1)
	w.putBytes16(s.L2)
	w.putBytes16(s.L3)
	w.putBytes16(s.L4)
}

func (r *binReader) getScopePath() (stqueue.ScopePath, error) {
	var s stqueue.ScopePath
	if r.remaining() < queueScopePathWireSize {
		return s, fmt.Errorf("%w: truncated scope path", ErrInvalidMessage)
	}
	var err error
	if s.L1, err = r.getBytes16(); err != nil {
		return s, err
	}
	if s.L2, err = r.getBytes16(); err != nil {
		return s, err
	}
	if s.L3, err = r.getBytes16(); err != nil {
		return s, err
	}
	if s.L4, err = r.getBytes16(); err != nil {
		return s, err
	}
	return s, nil
}

func (w *binWriter) putOptBytes16(b *[16]byte) {
	if b == nil {
		w.putBool(false)
		return
	}
	w.putBool(true)
	w.putBytes16(*b)
}

func (r *binReader) getOptBytes16() (*[16]byte, error) {
	has, err := r.getBool()
	if err != nil || !has {
		return nil, err
	}
	v, err := r.getBytes16()
	if err != nil {
		return nil, err
	}
	return &v, nil
}

func (w *binWriter) putOptScopePath(s *stqueue.ScopePath) {
	if s == nil {
		w.putBool(false)
		return
	}
	w.putBool(true)
	w.putScopePath(*s)
}

func (r *binReader) getOptScopePath() (*stqueue.ScopePath, error) {
	has, err := r.getBool()
	if err != nil || !has {
		return nil, err
	}
	v, err := r.getScopePath()
	if err != nil {
		return nil, err
	}
	return &v, nil
}

func (w *binWriter) putHLLRegs(regs *[stqueue.HLLRegisters]uint8) {
	w.buf = append(w.buf, regs[:]...)
}

func (r *binReader) getHLLRegs() ([stqueue.HLLRegisters]uint8, error) {
	var regs [stqueue.HLLRegisters]uint8
	if r.remaining() < stqueue.HLLRegisters {
		return regs, fmt.Errorf("%w: truncated HLL registers", ErrInvalidMessage)
	}
	copy(regs[:], r.b[r.off:r.off+stqueue.HLLRegisters])
	r.off += stqueue.HLLRegisters
	return regs, nil
}

func validateEnqueueReqFields(r *stqueue.EnqueueReq) error {
	if uint64(len(r.ItemID)) > math.MaxUint32 ||
		uint64(len(r.ConstraintKeys)) > math.MaxUint32 ||
		uint64(len(r.Payload)) > math.MaxUint32 ||
		uint64(len(r.KeySample)) > math.MaxUint32 {
		return fmt.Errorf("%w: queue enqueue field exceeds uint32", ErrInvalidMessage)
	}
	return nil
}

func enqueueReqWireSize(r *stqueue.EnqueueReq) int {
	return queueEnqueueReqMinWireSize + len(r.ItemID) + len(r.ConstraintKeys) + len(r.Payload) + len(r.KeySample)
}

func (w *binWriter) putEnqueueReq(req stqueue.EnqueueReq) {
	w.putPointerKey(req.Pointer)
	w.putBytes(req.ItemID)
	w.putBytes16(req.GroupID)
	w.putInt64(req.AtMS)
	w.putUint16(req.Flags)
	w.putUint32(req.Attempt)
	w.putUint16(req.PointerFlags)
	w.putBool(req.Sequential)
	w.putBytes(req.ConstraintKeys)
	w.putBytes(req.Payload)
	w.putUint64(req.RawKeyHash)
	w.putBytes(req.KeySample)
	w.putUint16(req.PriorityHint)
	w.putUint64(req.PriorityVersion)
	w.putUint8(req.PriorityScopeLevel)
	w.putBytes16(req.SingletonKeyHash)
	w.putBool(req.HasSingletonKey)
	var flags uint8
	if req.TrackSingleton {
		flags |= queueEnqueueFlagTrackSingleton
	}
	if req.FinalizeOnEmpty {
		flags |= queueEnqueueFlagFinalizeOnEmpty
	}
	w.putUint8(flags)
}

func (r *binReader) getEnqueueReq() (stqueue.EnqueueReq, error) {
	return r.getEnqueueReqWithBorrow(false)
}

func (r *binReader) getEnqueueReqWithBorrow(borrow bool) (stqueue.EnqueueReq, error) {
	var req stqueue.EnqueueReq
	var err error
	if req.Pointer, err = r.getPointerKey(); err != nil {
		return req, err
	}
	if borrow {
		if req.ItemID, err = r.getBytesBorrowed(); err != nil {
			return req, err
		}
	} else {
		if req.ItemID, err = r.getBytes(); err != nil {
			return req, err
		}
	}
	if req.GroupID, err = r.getBytes16(); err != nil {
		return req, err
	}
	if req.AtMS, err = r.getInt64(); err != nil {
		return req, err
	}
	if req.Flags, err = r.getUint16(); err != nil {
		return req, err
	}
	if req.Attempt, err = r.getUint32(); err != nil {
		return req, err
	}
	if req.PointerFlags, err = r.getUint16(); err != nil {
		return req, err
	}
	if req.Sequential, err = r.getBool(); err != nil {
		return req, err
	}
	if borrow {
		if req.ConstraintKeys, err = r.getBytesBorrowed(); err != nil {
			return req, err
		}
		if req.Payload, err = r.getBytesBorrowed(); err != nil {
			return req, err
		}
	} else {
		if req.ConstraintKeys, err = r.getBytes(); err != nil {
			return req, err
		}
		if req.Payload, err = r.getBytes(); err != nil {
			return req, err
		}
	}
	if req.RawKeyHash, err = r.getUint64(); err != nil {
		return req, err
	}
	if borrow {
		if req.KeySample, err = r.getBytesBorrowed(); err != nil {
			return req, err
		}
	} else {
		if req.KeySample, err = r.getBytes(); err != nil {
			return req, err
		}
	}
	if req.PriorityHint, err = r.getUint16(); err != nil {
		return req, err
	}
	if req.PriorityVersion, err = r.getUint64(); err != nil {
		return req, err
	}
	if req.PriorityScopeLevel, err = r.getUint8(); err != nil {
		return req, err
	}
	if req.SingletonKeyHash, err = r.getBytes16(); err != nil {
		return req, err
	}
	if req.HasSingletonKey, err = r.getBool(); err != nil {
		return req, err
	}
	flags, err := r.getUint8()
	if err != nil {
		return req, err
	}
	req.TrackSingleton = flags&queueEnqueueFlagTrackSingleton != 0
	req.FinalizeOnEmpty = flags&queueEnqueueFlagFinalizeOnEmpty != 0
	return req, nil
}

func (w *binWriter) putEnqueueResp(res stqueue.EnqueueResp) {
	w.putUint64(res.LSN)
	w.putItemKey(res.ItemIDHash)
	w.putBytes16(res.ExistingGroupID)
}

func (r *binReader) getEnqueueResp() (stqueue.EnqueueResp, error) {
	var res stqueue.EnqueueResp
	var err error
	if res.LSN, err = r.getUint64(); err != nil {
		return res, err
	}
	if res.ItemIDHash, err = r.getItemKey(); err != nil {
		return res, err
	}
	if res.ExistingGroupID, err = r.getBytes16(); err != nil {
		return res, err
	}
	return res, nil
}

func (w *binWriter) putColdLocHint(h coldqueue.ColdLocHint) {
	w.putUint32(h.BlockID)
	w.putUint64(h.BlockEpoch)
	w.putUint16(h.SlotOrPage)
	w.putUint8(uint8(h.BlockType))
	w.putBool(h.Valid)
}

func (r *binReader) getColdLocHint() (coldqueue.ColdLocHint, error) {
	var h coldqueue.ColdLocHint
	var err error
	if h.BlockID, err = r.getUint32(); err != nil {
		return h, err
	}
	if h.BlockEpoch, err = r.getUint64(); err != nil {
		return h, err
	}
	if h.SlotOrPage, err = r.getUint16(); err != nil {
		return h, err
	}
	bt, err := r.getUint8()
	if err != nil {
		return h, err
	}
	h.BlockType = coldqueue.BlockType(bt)
	if h.Valid, err = r.getBool(); err != nil {
		return h, err
	}
	return h, nil
}

func (w *binWriter) putGroupJobSummary(s stqueue.GroupJobSummary) {
	w.putItemKey(s.ItemIDHash)
	w.putBytes16([16]byte(s.PointerHash))
	w.putPointerKey(s.Pointer)
	w.putInt64(s.AtMS)
	w.putUint64(s.EnqueueLSN)
	w.putBool(s.InProg)
	w.putBool(s.InL0)
	w.putBool(s.InCold)
	w.putColdLocHint(s.ColdLoc)
}

func (r *binReader) getGroupJobSummary() (stqueue.GroupJobSummary, error) {
	var s stqueue.GroupJobSummary
	var err error
	if s.ItemIDHash, err = r.getItemKey(); err != nil {
		return s, err
	}
	ph, err := r.getBytes16()
	if err != nil {
		return s, err
	}
	s.PointerHash = coldqueue.PointerHash(ph)
	if s.Pointer, err = r.getPointerKey(); err != nil {
		return s, err
	}
	if s.AtMS, err = r.getInt64(); err != nil {
		return s, err
	}
	if s.EnqueueLSN, err = r.getUint64(); err != nil {
		return s, err
	}
	if s.InProg, err = r.getBool(); err != nil {
		return s, err
	}
	if s.InL0, err = r.getBool(); err != nil {
		return s, err
	}
	if s.InCold, err = r.getBool(); err != nil {
		return s, err
	}
	if s.ColdLoc, err = r.getColdLocHint(); err != nil {
		return s, err
	}
	return s, nil
}

func topKeySliceWireSize(entries []stqueue.TopKeyEntry) (int, error) {
	if uint64(len(entries)) > math.MaxUint32 {
		return 0, fmt.Errorf("%w: top key count %d exceeds uint32", ErrInvalidMessage, len(entries))
	}
	sz := 4
	for i := range entries {
		if uint64(len(entries[i].KeySample)) > math.MaxUint32 {
			return 0, fmt.Errorf("%w: top key sample exceeds uint32", ErrInvalidMessage)
		}
		sz += queueTopKeyEntryMinWireSize + len(entries[i].KeySample)
	}
	return sz, nil
}

func (w *binWriter) putTopKeySlice(entries []stqueue.TopKeyEntry) {
	w.putUint32(uint32(len(entries)))
	for i := range entries {
		e := &entries[i]
		w.putUint64(e.KeyHash)
		w.putBytes(e.KeySample)
		w.putUint64(e.Count)
		w.putUint64(e.Error)
	}
}

func (r *binReader) getTopKeySlice() ([]stqueue.TopKeyEntry, error) {
	n, err := r.getUint32()
	if err != nil {
		return nil, err
	}
	if uint64(n) > uint64(r.remaining()/queueTopKeyEntryMinWireSize) || n > math.MaxInt32 {
		return nil, fmt.Errorf("%w: implausible top key count %d", ErrInvalidMessage, n)
	}
	if n == 0 {
		return nil, nil
	}
	out := make([]stqueue.TopKeyEntry, n)
	for i := range n {
		if out[i].KeyHash, err = r.getUint64(); err != nil {
			return nil, err
		}
		if out[i].KeySample, err = r.getBytes(); err != nil {
			return nil, err
		}
		if out[i].Count, err = r.getUint64(); err != nil {
			return nil, err
		}
		if out[i].Error, err = r.getUint64(); err != nil {
			return nil, err
		}
	}
	return out, nil
}

func validateStoredItemFields(it *stqueue.StoredItem) error {
	if uint64(len(it.ItemID)) > math.MaxUint32 ||
		uint64(len(it.ConstraintKeys)) > math.MaxUint32 ||
		uint64(len(it.Payload)) > math.MaxUint32 ||
		uint64(len(it.ClientID)) > math.MaxUint32 {
		return fmt.Errorf("%w: stored item field exceeds uint32", ErrInvalidMessage)
	}
	return validateLogicalLeaseTokenWire(it.LogicalToken)
}

func queueStoredItemWireSize(it *stqueue.StoredItem) int {
	return queueStoredItemMinWireSize + len(it.ItemID) + len(it.ConstraintKeys) + len(it.Payload) + len(it.ClientID)
}

func (w *binWriter) putStoredItem(it stqueue.StoredItem) {
	w.putPointerKey(it.Pointer)
	w.putBytes(it.ItemID)
	w.putItemKey(it.ItemIDHash)
	w.putBytes16(it.GroupID)
	w.putInt64(it.AtMS)
	w.putUint64(it.EnqueueLSN)
	w.putUint16(it.Flags)
	w.putBytes(it.ConstraintKeys)
	w.putBytes(it.Payload)
	w.putUint32(it.Attempt)
	w.putUint32(it.ScavengeCount)
	w.putUint32(it.ProvisionalExpiries)
	w.putBool(it.InProgress)
	w.putUint64(it.LeaseToken)
	w.putLogicalLeaseToken(it.LogicalToken)
	w.putInt64(it.LeaseExpiresAtMS)
	w.putString(it.ClientID)
	w.putBool(it.Provisional)
	w.putUint8(uint8(it.Location))
}

func (r *binReader) getStoredItem() (stqueue.StoredItem, error) {
	var it stqueue.StoredItem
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
	if it.Attempt, err = r.getUint32(); err != nil {
		return it, err
	}
	if it.ScavengeCount, err = r.getUint32(); err != nil {
		return it, err
	}
	if it.ProvisionalExpiries, err = r.getUint32(); err != nil {
		return it, err
	}
	if it.InProgress, err = r.getBool(); err != nil {
		return it, err
	}
	if it.LeaseToken, err = r.getUint64(); err != nil {
		return it, err
	}
	if it.LogicalToken, err = r.getLogicalLeaseToken(); err != nil {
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
	loc, err := r.getUint8()
	if err != nil {
		return it, err
	}
	it.Location = stqueue.ItemLocation(loc)
	return it, nil
}

func bucketRankingEntryWireSize(e *stqueue.BucketRankingEntry) (int, error) {
	if uint64(len(e.BurndownSource)) > math.MaxUint32 {
		return 0, fmt.Errorf("%w: burndown source exceeds uint32", ErrInvalidMessage)
	}
	tkSize, err := topKeySliceWireSize(e.TopKeys)
	if err != nil {
		return 0, err
	}
	return queueBucketRankingMinWireSize - 4 + tkSize + len(e.BurndownSource), nil
}

func (w *binWriter) putBucketRankingEntry(e stqueue.BucketRankingEntry) {
	w.putPointerKey(e.Pointer)
	w.putInt64(e.Depth)
	w.putInt64(e.HotCount)
	w.putInt64(e.L0Count)
	w.putInt64(e.ColdCount)
	w.putInt64(e.InProgCount)
	w.putBool(e.Parked)
	w.putInt64(e.ParkWakeAtMS)
	w.putInt64(e.NextAtMS)
	w.putFloat64(e.EstCardinality)
	w.putTopKeySlice(e.TopKeys)
	w.putUint64(e.TotalObserved)
	w.putFloat64(e.MeanExecTimeMS)
	w.putFloat64(e.CompletionRate)
	w.putFloat64(e.EstBurndownSec)
	w.putBool(e.BurndownKnown)
	w.putString(e.BurndownSource)
}

func (r *binReader) getBucketRankingEntry() (stqueue.BucketRankingEntry, error) {
	var e stqueue.BucketRankingEntry
	var err error
	if e.Pointer, err = r.getPointerKey(); err != nil {
		return e, err
	}
	if e.Depth, err = r.getInt64(); err != nil {
		return e, err
	}
	if e.HotCount, err = r.getInt64(); err != nil {
		return e, err
	}
	if e.L0Count, err = r.getInt64(); err != nil {
		return e, err
	}
	if e.ColdCount, err = r.getInt64(); err != nil {
		return e, err
	}
	if e.InProgCount, err = r.getInt64(); err != nil {
		return e, err
	}
	if e.Parked, err = r.getBool(); err != nil {
		return e, err
	}
	if e.ParkWakeAtMS, err = r.getInt64(); err != nil {
		return e, err
	}
	if e.NextAtMS, err = r.getInt64(); err != nil {
		return e, err
	}
	if e.EstCardinality, err = r.getFloat64(); err != nil {
		return e, err
	}
	if e.TopKeys, err = r.getTopKeySlice(); err != nil {
		return e, err
	}
	if e.TotalObserved, err = r.getUint64(); err != nil {
		return e, err
	}
	if e.MeanExecTimeMS, err = r.getFloat64(); err != nil {
		return e, err
	}
	if e.CompletionRate, err = r.getFloat64(); err != nil {
		return e, err
	}
	if e.EstBurndownSec, err = r.getFloat64(); err != nil {
		return e, err
	}
	if e.BurndownKnown, err = r.getBool(); err != nil {
		return e, err
	}
	if e.BurndownSource, err = r.getString(); err != nil {
		return e, err
	}
	return e, nil
}

func (w *binWriter) putBucketRankingSlice(entries []stqueue.BucketRankingEntry) {
	w.putUint32(uint32(len(entries)))
	for i := range entries {
		w.putBucketRankingEntry(entries[i])
	}
}

func (r *binReader) getBucketRankingSlice() ([]stqueue.BucketRankingEntry, error) {
	n, err := r.getUint32()
	if err != nil {
		return nil, err
	}
	if uint64(n) > uint64(r.remaining()/queueBucketRankingMinWireSize) || n > math.MaxInt32 {
		return nil, fmt.Errorf("%w: implausible bucket ranking count %d", ErrInvalidMessage, n)
	}
	if n == 0 {
		return nil, nil
	}
	out := make([]stqueue.BucketRankingEntry, n)
	for i := range n {
		if out[i], err = r.getBucketRankingEntry(); err != nil {
			return nil, err
		}
	}
	return out, nil
}

func (w *binWriter) putBucketInspection(bi stqueue.BucketInspection) {
	w.putBucketRankingEntry(bi.BucketRankingEntry)
	w.putUint16(bi.Priority)
	w.putBool(bi.Paused)
}

func (r *binReader) getBucketInspection() (stqueue.BucketInspection, error) {
	var bi stqueue.BucketInspection
	var err error
	if bi.BucketRankingEntry, err = r.getBucketRankingEntry(); err != nil {
		return bi, err
	}
	if bi.Priority, err = r.getUint16(); err != nil {
		return bi, err
	}
	if bi.Paused, err = r.getBool(); err != nil {
		return bi, err
	}
	return bi, nil
}

func (w *binWriter) putPointerSummary(p stqueue.PointerSummary) {
	w.putPointerKey(p.Pointer)
	w.putInt64(p.MinAtMS)
	w.putInt64(p.HotCount)
	w.putInt64(p.L0Count)
	w.putInt64(p.ColdCount)
	w.putInt64(p.ColdWheelCount)
	w.putInt64(p.InProgCount)
	w.putInt64(p.ProvisionalCount)
	w.putBool(p.AwaitingConfirm)
	w.putInt64(p.ProvisionalLeaseUntilMS)
	w.putBool(p.Parked)
	w.putInt64(p.ParkWakeAtMS)
	w.putBool(p.Paused)
	w.putBool(p.Sequential)
}

func (r *binReader) getPointerSummary() (stqueue.PointerSummary, error) {
	var p stqueue.PointerSummary
	var err error
	if p.Pointer, err = r.getPointerKey(); err != nil {
		return p, err
	}
	if p.MinAtMS, err = r.getInt64(); err != nil {
		return p, err
	}
	if p.HotCount, err = r.getInt64(); err != nil {
		return p, err
	}
	if p.L0Count, err = r.getInt64(); err != nil {
		return p, err
	}
	if p.ColdCount, err = r.getInt64(); err != nil {
		return p, err
	}
	if p.ColdWheelCount, err = r.getInt64(); err != nil {
		return p, err
	}
	if p.InProgCount, err = r.getInt64(); err != nil {
		return p, err
	}
	if p.ProvisionalCount, err = r.getInt64(); err != nil {
		return p, err
	}
	if p.AwaitingConfirm, err = r.getBool(); err != nil {
		return p, err
	}
	if p.ProvisionalLeaseUntilMS, err = r.getInt64(); err != nil {
		return p, err
	}
	if p.Parked, err = r.getBool(); err != nil {
		return p, err
	}
	if p.ParkWakeAtMS, err = r.getInt64(); err != nil {
		return p, err
	}
	if p.Paused, err = r.getBool(); err != nil {
		return p, err
	}
	if p.Sequential, err = r.getBool(); err != nil {
		return p, err
	}
	return p, nil
}

func (w *binWriter) putReadyEvent(ev stqueue.ReadyEvent) {
	w.putUint8(uint8(ev.Kind))
	w.putPointerKey(ev.Pointer)
	w.putInt64(ev.MinAtMS)
	w.putInt64(ev.Count)
	w.putInt64(ev.WakeAtMS)
	w.putUint16(ev.Priority)
	w.putInt64(ev.ProvisionalCount)
	w.putBool(ev.AwaitingConfirm)
	w.putInt64(ev.ProvisionalLeaseUntilMS)
}

func (r *binReader) getReadyEvent() (stqueue.ReadyEvent, error) {
	var ev stqueue.ReadyEvent
	var err error
	kind, err := r.getUint8()
	if err != nil {
		return ev, err
	}
	ev.Kind = stqueue.ReadyEventKind(kind)
	if ev.Pointer, err = r.getPointerKey(); err != nil {
		return ev, err
	}
	if ev.MinAtMS, err = r.getInt64(); err != nil {
		return ev, err
	}
	if ev.Count, err = r.getInt64(); err != nil {
		return ev, err
	}
	if ev.WakeAtMS, err = r.getInt64(); err != nil {
		return ev, err
	}
	if ev.Priority, err = r.getUint16(); err != nil {
		return ev, err
	}
	if ev.ProvisionalCount, err = r.getInt64(); err != nil {
		return ev, err
	}
	if ev.AwaitingConfirm, err = r.getBool(); err != nil {
		return ev, err
	}
	if ev.ProvisionalLeaseUntilMS, err = r.getInt64(); err != nil {
		return ev, err
	}
	return ev, nil
}

func (w *binWriter) putLittlesLawMetrics(m stqueue.LittlesLawMetrics) {
	w.putScopePath(m.Scope)
	w.putInt64(m.BacklogSize)
	w.putInt64(m.InProgCount)
	w.putInt64(m.TotalWIP)
	w.putInt64(m.EnqueueCount)
	w.putInt64(m.ClaimCount)
	w.putInt64(m.AckCount)
	w.putInt64(m.ScavengeCount)
	w.putInt64(m.SumSystemWaitMS)
	w.putInt64(m.SumSojournWaitMS)
	w.putInt64(m.SumQueueWaitMS)
	w.putInt64(m.SumExecTimeMS)
	w.putFloat64(m.ArrivalRate)
	w.putFloat64(m.DispatchRate)
	w.putFloat64(m.CompletionRate)
	w.putFloat64(m.ScavengeRate)
	w.putFloat64(m.MeanSystemWaitMS)
	w.putFloat64(m.MeanSojournWaitMS)
	w.putFloat64(m.MeanQueueWaitMS)
	w.putFloat64(m.MeanExecTimeMS)
	w.putFloat64(m.ImpliedQueueWaitSec)
	w.putFloat64(m.ImpliedWIPTimeSec)
	w.putFloat64(m.ImpliedTotalResidenceSec)
	w.putFloat64(m.EstDrainSec)
	w.putFloat64(m.SaturationRatio)
	w.putFloat64(m.LittlesLawDrift)
}

func (r *binReader) getLittlesLawMetrics() (stqueue.LittlesLawMetrics, error) {
	var m stqueue.LittlesLawMetrics
	var err error
	if m.Scope, err = r.getScopePath(); err != nil {
		return m, err
	}
	if m.BacklogSize, err = r.getInt64(); err != nil {
		return m, err
	}
	if m.InProgCount, err = r.getInt64(); err != nil {
		return m, err
	}
	if m.TotalWIP, err = r.getInt64(); err != nil {
		return m, err
	}
	if m.EnqueueCount, err = r.getInt64(); err != nil {
		return m, err
	}
	if m.ClaimCount, err = r.getInt64(); err != nil {
		return m, err
	}
	if m.AckCount, err = r.getInt64(); err != nil {
		return m, err
	}
	if m.ScavengeCount, err = r.getInt64(); err != nil {
		return m, err
	}
	if m.SumSystemWaitMS, err = r.getInt64(); err != nil {
		return m, err
	}
	if m.SumSojournWaitMS, err = r.getInt64(); err != nil {
		return m, err
	}
	if m.SumQueueWaitMS, err = r.getInt64(); err != nil {
		return m, err
	}
	if m.SumExecTimeMS, err = r.getInt64(); err != nil {
		return m, err
	}
	if m.ArrivalRate, err = r.getFloat64(); err != nil {
		return m, err
	}
	if m.DispatchRate, err = r.getFloat64(); err != nil {
		return m, err
	}
	if m.CompletionRate, err = r.getFloat64(); err != nil {
		return m, err
	}
	if m.ScavengeRate, err = r.getFloat64(); err != nil {
		return m, err
	}
	if m.MeanSystemWaitMS, err = r.getFloat64(); err != nil {
		return m, err
	}
	if m.MeanSojournWaitMS, err = r.getFloat64(); err != nil {
		return m, err
	}
	if m.MeanQueueWaitMS, err = r.getFloat64(); err != nil {
		return m, err
	}
	if m.MeanExecTimeMS, err = r.getFloat64(); err != nil {
		return m, err
	}
	if m.ImpliedQueueWaitSec, err = r.getFloat64(); err != nil {
		return m, err
	}
	if m.ImpliedWIPTimeSec, err = r.getFloat64(); err != nil {
		return m, err
	}
	if m.ImpliedTotalResidenceSec, err = r.getFloat64(); err != nil {
		return m, err
	}
	if m.EstDrainSec, err = r.getFloat64(); err != nil {
		return m, err
	}
	if m.SaturationRatio, err = r.getFloat64(); err != nil {
		return m, err
	}
	if m.LittlesLawDrift, err = r.getFloat64(); err != nil {
		return m, err
	}
	return m, nil
}

func (w *binWriter) putLittlesLawSlice(entries []stqueue.LittlesLawMetrics) {
	w.putUint32(uint32(len(entries)))
	for i := range entries {
		w.putLittlesLawMetrics(entries[i])
	}
}

func (r *binReader) getLittlesLawSlice() ([]stqueue.LittlesLawMetrics, error) {
	n, err := r.getUint32()
	if err != nil {
		return nil, err
	}
	if uint64(n) > uint64(r.remaining()/queueLittlesLawWireSize) || n > math.MaxInt32 {
		return nil, fmt.Errorf("%w: implausible littles law count %d", ErrInvalidMessage, n)
	}
	if n == 0 {
		return nil, nil
	}
	out := make([]stqueue.LittlesLawMetrics, n)
	for i := range n {
		if out[i], err = r.getLittlesLawMetrics(); err != nil {
			return nil, err
		}
	}
	return out, nil
}

// --- QueueCommitLease ---

func EncodeQueueCommitLeaseReq(req QueueCommitLeaseReq) ([]byte, error) {
	return appendQueueCommitLeaseReq(nil, req)
}

func appendQueueCommitLeaseReq(dst []byte, req QueueCommitLeaseReq) ([]byte, error) {
	if uint64(len(req.Req.Ack.ClientID)) > math.MaxUint32 || uint64(len(req.Req.Next)) > math.MaxUint32 {
		return nil, fmt.Errorf("%w: queue commit lease field exceeds uint32", ErrInvalidMessage)
	}
	if err := validateLogicalLeaseTokenWire(req.Req.Ack.LogicalToken); err != nil {
		return nil, err
	}
	hint := queueClientHeaderSize + queueAckLeaseMinWireSize + len(req.Req.Ack.ClientID) + 4
	for i := range req.Req.Next {
		if err := validateEnqueueReqFields(&req.Req.Next[i]); err != nil {
			return nil, err
		}
		hint += enqueueReqWireSize(&req.Req.Next[i])
	}
	w := newBinWriterInto(dst, hint)
	w.putQueueClientHeader(req.Header)
	w.putAckLeaseReq(req.Req.Ack)
	w.putUint32(uint32(len(req.Req.Next)))
	for i := range req.Req.Next {
		w.putEnqueueReq(req.Req.Next[i])
	}
	return w.buf, nil
}

func DecodeQueueCommitLeaseReq(b []byte) (QueueCommitLeaseReq, error) {
	return decodeQueueCommitLeaseReq(b, false)
}

// decodeQueueCommitLeaseReqBorrowed decodes QueueCommitLeaseReq while borrowing
// ItemID, ConstraintKeys, Payload, and KeySample of each Next enqueue directly
// from b. Callers must not retain those slices after b is reused or released.
func decodeQueueCommitLeaseReqBorrowed(b []byte) (QueueCommitLeaseReq, error) {
	return decodeQueueCommitLeaseReq(b, true)
}

func decodeQueueCommitLeaseReq(b []byte, borrow bool) (QueueCommitLeaseReq, error) {
	r := newBinReader(b)
	var req QueueCommitLeaseReq
	var err error
	if req.Header, err = r.getQueueClientHeader(); err != nil {
		return req, err
	}
	if req.Req.Ack, err = r.getAckLeaseReq(); err != nil {
		return req, err
	}
	n, err := r.getUint32()
	if err != nil {
		return req, err
	}
	if uint64(n) > uint64(r.remaining()/queueEnqueueReqMinWireSize) || n > math.MaxInt32 {
		return req, fmt.Errorf("%w: implausible queue commit lease next count %d", ErrInvalidMessage, n)
	}
	if n > 0 {
		req.Req.Next = make([]stqueue.EnqueueReq, n)
		for i := range n {
			if req.Req.Next[i], err = r.getEnqueueReqWithBorrow(borrow); err != nil {
				return req, err
			}
		}
	}
	if err := r.checkDone(); err != nil {
		return req, err
	}
	return req, nil
}

func EncodeQueueCommitLeaseResp(resp QueueCommitLeaseResp) ([]byte, error) {
	return appendQueueCommitLeaseResp(nil, resp)
}

func queueCommitLeaseRespHint(resp *QueueCommitLeaseResp) (int, error) {
	if resp.Err.Code != WireErrNone {
		return wireErrHint(resp.Err), nil
	}
	if uint64(len(resp.Results)) > math.MaxUint32 {
		return 0, fmt.Errorf("%w: queue commit lease results count %d exceeds uint32", ErrInvalidMessage, len(resp.Results))
	}
	return wireErrHint(resp.Err) + 4 + len(resp.Results)*queueEnqueueRespWireSize, nil
}

func appendQueueCommitLeaseResp(dst []byte, resp QueueCommitLeaseResp) ([]byte, error) {
	hint, err := queueCommitLeaseRespHint(&resp)
	if err != nil {
		return nil, err
	}
	return appendQueueCommitLeaseRespWithHint(dst, resp, hint), nil
}

func appendQueueCommitLeaseRespWithHint(dst []byte, resp QueueCommitLeaseResp, hint int) []byte {
	w := newBinWriterInto(dst, hint)
	w.putWireError(resp.Err)
	if resp.Err.Code != WireErrNone {
		return w.buf
	}
	w.putUint32(uint32(len(resp.Results)))
	for i := range resp.Results {
		w.putEnqueueResp(resp.Results[i])
	}
	return w.buf
}

func encodeQueueCommitLeaseRespMaybePooled(poolResp bool, resp QueueCommitLeaseResp) ([]byte, *[]byte, error) {
	hint, err := queueCommitLeaseRespHint(&resp)
	if err != nil {
		return nil, nil, err
	}
	if !poolResp {
		return appendQueueCommitLeaseRespWithHint(nil, resp, hint), nil, nil
	}
	bp := acquireBinBuf(hint)
	b := appendQueueCommitLeaseRespWithHint((*bp)[:0], resp, hint)
	*bp = b
	return b, bp, nil
}

func DecodeQueueCommitLeaseResp(b []byte) (QueueCommitLeaseResp, error) {
	r := newBinReader(b)
	var resp QueueCommitLeaseResp
	var err error
	if resp.Err, err = r.getWireError(); err != nil {
		return resp, err
	}
	if resp.Err.Code == WireErrNone {
		n, err := r.getUint32()
		if err != nil {
			return resp, err
		}
		if uint64(n) > uint64(r.remaining()/queueEnqueueRespWireSize) || n > math.MaxInt32 {
			return resp, fmt.Errorf("%w: implausible queue commit lease result count %d", ErrInvalidMessage, n)
		}
		if n > 0 {
			resp.Results = make([]stqueue.EnqueueResp, n)
			for i := range n {
				if resp.Results[i], err = r.getEnqueueResp(); err != nil {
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

// --- QueueCancelItem ---

func EncodeQueueCancelItemReq(req QueueCancelItemReq) ([]byte, error) {
	return appendQueueCancelItemReq(nil, req)
}

func appendQueueCancelItemReq(dst []byte, req QueueCancelItemReq) ([]byte, error) {
	w := newBinWriterInto(dst, queueClientHeaderSize+queuePointerKeyWireSize+queueItemKeyWireSize+16)
	w.putQueueClientHeader(req.Header)
	w.putPointerKey(req.Req.Pointer)
	w.putItemKey(req.Req.ItemIDHash)
	w.putBytes16(req.Req.GroupID)
	return w.buf, nil
}

func DecodeQueueCancelItemReq(b []byte) (QueueCancelItemReq, error) {
	r := newBinReader(b)
	var req QueueCancelItemReq
	var err error
	if req.Header, err = r.getQueueClientHeader(); err != nil {
		return req, err
	}
	if req.Req.Pointer, err = r.getPointerKey(); err != nil {
		return req, err
	}
	if req.Req.ItemIDHash, err = r.getItemKey(); err != nil {
		return req, err
	}
	if req.Req.GroupID, err = r.getBytes16(); err != nil {
		return req, err
	}
	if err := r.checkDone(); err != nil {
		return req, err
	}
	return req, nil
}

func EncodeQueueCancelItemResp(resp QueueCancelItemResp) ([]byte, error) {
	w := newBinWriter(wireErrHint(resp.Err))
	w.putWireError(resp.Err)
	return w.buf, nil
}

func DecodeQueueCancelItemResp(b []byte) (QueueCancelItemResp, error) {
	r := newBinReader(b)
	var resp QueueCancelItemResp
	var err error
	if resp.Err, err = r.getWireError(); err != nil {
		return resp, err
	}
	if err := r.checkDone(); err != nil {
		return resp, err
	}
	return resp, nil
}

// --- QueueCancelPointer ---

func EncodeQueueCancelPointerReq(req QueueCancelPointerReq) ([]byte, error) {
	return appendQueueCancelPointerReq(nil, req)
}

func appendQueueCancelPointerReq(dst []byte, req QueueCancelPointerReq) ([]byte, error) {
	w := newBinWriterInto(dst, queueClientHeaderSize+queuePointerKeyWireSize)
	w.putQueueClientHeader(req.Header)
	w.putPointerKey(req.Pointer)
	return w.buf, nil
}

func DecodeQueueCancelPointerReq(b []byte) (QueueCancelPointerReq, error) {
	r := newBinReader(b)
	var req QueueCancelPointerReq
	var err error
	if req.Header, err = r.getQueueClientHeader(); err != nil {
		return req, err
	}
	if req.Pointer, err = r.getPointerKey(); err != nil {
		return req, err
	}
	if err := r.checkDone(); err != nil {
		return req, err
	}
	return req, nil
}

func EncodeQueueCancelPointerResp(resp QueueCancelPointerResp) ([]byte, error) {
	w := newBinWriter(wireErrHint(resp.Err))
	w.putWireError(resp.Err)
	return w.buf, nil
}

func DecodeQueueCancelPointerResp(b []byte) (QueueCancelPointerResp, error) {
	r := newBinReader(b)
	var resp QueueCancelPointerResp
	var err error
	if resp.Err, err = r.getWireError(); err != nil {
		return resp, err
	}
	if err := r.checkDone(); err != nil {
		return resp, err
	}
	return resp, nil
}

// --- QueueCancelGroup ---

func EncodeQueueCancelGroupReq(req QueueCancelGroupReq) ([]byte, error) {
	return appendQueueCancelGroupReq(nil, req)
}

func appendQueueCancelGroupReq(dst []byte, req QueueCancelGroupReq) ([]byte, error) {
	w := newBinWriterInto(dst, queueClientHeaderSize+32)
	w.putQueueClientHeader(req.Header)
	w.putBytes16(req.Req.GroupID)
	w.putBytes16(req.Req.GroupScope)
	return w.buf, nil
}

func DecodeQueueCancelGroupReq(b []byte) (QueueCancelGroupReq, error) {
	r := newBinReader(b)
	var req QueueCancelGroupReq
	var err error
	if req.Header, err = r.getQueueClientHeader(); err != nil {
		return req, err
	}
	if req.Req.GroupID, err = r.getBytes16(); err != nil {
		return req, err
	}
	if req.Req.GroupScope, err = r.getBytes16(); err != nil {
		return req, err
	}
	if err := r.checkDone(); err != nil {
		return req, err
	}
	return req, nil
}

func EncodeQueueCancelGroupResp(resp QueueCancelGroupResp) ([]byte, error) {
	w := newBinWriter(wireErrHint(resp.Err))
	w.putWireError(resp.Err)
	return w.buf, nil
}

func DecodeQueueCancelGroupResp(b []byte) (QueueCancelGroupResp, error) {
	r := newBinReader(b)
	var resp QueueCancelGroupResp
	var err error
	if resp.Err, err = r.getWireError(); err != nil {
		return resp, err
	}
	if err := r.checkDone(); err != nil {
		return resp, err
	}
	return resp, nil
}

// --- QueueBulkCancel ---

func EncodeQueueBulkCancelReq(req QueueBulkCancelReq) ([]byte, error) {
	return appendQueueBulkCancelReq(nil, req)
}

func appendQueueBulkCancelReq(dst []byte, req QueueBulkCancelReq) ([]byte, error) {
	w := newBinWriterInto(dst, queueClientHeaderSize+16+8+8)
	w.putQueueClientHeader(req.Header)
	w.putBytes16(req.Req.GroupScope)
	w.putInt64(req.Req.StartMS)
	w.putInt64(req.Req.EndMS)
	return w.buf, nil
}

func DecodeQueueBulkCancelReq(b []byte) (QueueBulkCancelReq, error) {
	r := newBinReader(b)
	var req QueueBulkCancelReq
	var err error
	if req.Header, err = r.getQueueClientHeader(); err != nil {
		return req, err
	}
	if req.Req.GroupScope, err = r.getBytes16(); err != nil {
		return req, err
	}
	if req.Req.StartMS, err = r.getInt64(); err != nil {
		return req, err
	}
	if req.Req.EndMS, err = r.getInt64(); err != nil {
		return req, err
	}
	if err := r.checkDone(); err != nil {
		return req, err
	}
	return req, nil
}

func EncodeQueueBulkCancelResp(resp QueueBulkCancelResp) ([]byte, error) {
	w := newBinWriter(wireErrHint(resp.Err))
	w.putWireError(resp.Err)
	return w.buf, nil
}

func DecodeQueueBulkCancelResp(b []byte) (QueueBulkCancelResp, error) {
	r := newBinReader(b)
	var resp QueueBulkCancelResp
	var err error
	if resp.Err, err = r.getWireError(); err != nil {
		return resp, err
	}
	if err := r.checkDone(); err != nil {
		return resp, err
	}
	return resp, nil
}

// --- QueueParkBucket ---

func EncodeQueueParkBucketReq(req QueueParkBucketReq) ([]byte, error) {
	return appendQueueParkBucketReq(nil, req)
}

func appendQueueParkBucketReq(dst []byte, req QueueParkBucketReq) ([]byte, error) {
	w := newBinWriterInto(dst, queueClientHeaderSize+queuePointerKeyWireSize+16)
	w.putQueueClientHeader(req.Header)
	w.putPointerKey(req.Req.Pointer)
	w.putInt64(req.Req.WakeAtMS)
	w.putInt64(req.Req.TTLMS)
	return w.buf, nil
}

func DecodeQueueParkBucketReq(b []byte) (QueueParkBucketReq, error) {
	r := newBinReader(b)
	var req QueueParkBucketReq
	var err error
	if req.Header, err = r.getQueueClientHeader(); err != nil {
		return req, err
	}
	if req.Req.Pointer, err = r.getPointerKey(); err != nil {
		return req, err
	}
	if req.Req.WakeAtMS, err = r.getInt64(); err != nil {
		return req, err
	}
	if req.Req.TTLMS, err = r.getInt64(); err != nil {
		return req, err
	}
	if err := r.checkDone(); err != nil {
		return req, err
	}
	return req, nil
}

func EncodeQueueParkBucketResp(resp QueueParkBucketResp) ([]byte, error) {
	w := newBinWriter(wireErrHint(resp.Err))
	w.putWireError(resp.Err)
	return w.buf, nil
}

func DecodeQueueParkBucketResp(b []byte) (QueueParkBucketResp, error) {
	r := newBinReader(b)
	var resp QueueParkBucketResp
	var err error
	if resp.Err, err = r.getWireError(); err != nil {
		return resp, err
	}
	if err := r.checkDone(); err != nil {
		return resp, err
	}
	return resp, nil
}

// --- QueueWakeGroup ---

func EncodeQueueWakeGroupReq(req QueueWakeGroupReq) ([]byte, error) {
	return appendQueueWakeGroupReq(nil, req)
}

func appendQueueWakeGroupReq(dst []byte, req QueueWakeGroupReq) ([]byte, error) {
	hint := queueClientHeaderSize + 16 + 1
	if req.Req.Pointer != nil {
		hint += queuePointerKeyWireSize
	}
	w := newBinWriterInto(dst, hint)
	w.putQueueClientHeader(req.Header)
	w.putBytes16(req.Req.GroupScope)
	w.putOptPointerKey(req.Req.Pointer)
	return w.buf, nil
}

func DecodeQueueWakeGroupReq(b []byte) (QueueWakeGroupReq, error) {
	r := newBinReader(b)
	var req QueueWakeGroupReq
	var err error
	if req.Header, err = r.getQueueClientHeader(); err != nil {
		return req, err
	}
	if req.Req.GroupScope, err = r.getBytes16(); err != nil {
		return req, err
	}
	if req.Req.Pointer, err = r.getOptPointerKey(); err != nil {
		return req, err
	}
	if err := r.checkDone(); err != nil {
		return req, err
	}
	return req, nil
}

func EncodeQueueWakeGroupResp(resp QueueWakeGroupResp) ([]byte, error) {
	w := newBinWriter(wireErrHint(resp.Err))
	w.putWireError(resp.Err)
	return w.buf, nil
}

func DecodeQueueWakeGroupResp(b []byte) (QueueWakeGroupResp, error) {
	r := newBinReader(b)
	var resp QueueWakeGroupResp
	var err error
	if resp.Err, err = r.getWireError(); err != nil {
		return resp, err
	}
	if err := r.checkDone(); err != nil {
		return resp, err
	}
	return resp, nil
}

// --- QueueScavenge ---

func EncodeQueueScavengeReq(req QueueScavengeReq) ([]byte, error) {
	return appendQueueScavengeReq(nil, req)
}

func appendQueueScavengeReq(dst []byte, req QueueScavengeReq) ([]byte, error) {
	w := newBinWriterInto(dst, queueClientHeaderSize+16)
	w.putQueueClientHeader(req.Header)
	w.putInt64(int64(req.Req.MaxItems))
	w.putInt64(req.Req.RequeueDelayMS)
	return w.buf, nil
}

func DecodeQueueScavengeReq(b []byte) (QueueScavengeReq, error) {
	r := newBinReader(b)
	var req QueueScavengeReq
	var err error
	if req.Header, err = r.getQueueClientHeader(); err != nil {
		return req, err
	}
	maxItems, err := r.getInt64()
	if err != nil {
		return req, err
	}
	req.Req.MaxItems = int(maxItems)
	if req.Req.RequeueDelayMS, err = r.getInt64(); err != nil {
		return req, err
	}
	if err := r.checkDone(); err != nil {
		return req, err
	}
	return req, nil
}

func EncodeQueueScavengeResp(resp QueueScavengeResp) ([]byte, error) {
	hint := wireErrHint(resp.Err)
	if resp.Err.Code == WireErrNone {
		hint += 5 * 8
	}
	w := newBinWriter(hint)
	w.putWireError(resp.Err)
	if resp.Err.Code == WireErrNone {
		w.putInt64(int64(resp.Resp.Requeued))
		w.putInt64(int64(resp.Resp.ProvisionalRequeued))
		w.putInt64(int64(resp.Resp.ConfirmedRequeued))
		w.putInt64(int64(resp.Resp.DroppedCanceled))
		w.putInt64(int64(resp.Resp.ScavengeDropped))
	}
	return w.buf, nil
}

func DecodeQueueScavengeResp(b []byte) (QueueScavengeResp, error) {
	r := newBinReader(b)
	var resp QueueScavengeResp
	var err error
	if resp.Err, err = r.getWireError(); err != nil {
		return resp, err
	}
	if resp.Err.Code == WireErrNone {
		var v int64
		if v, err = r.getInt64(); err != nil {
			return resp, err
		}
		resp.Resp.Requeued = int(v)
		if v, err = r.getInt64(); err != nil {
			return resp, err
		}
		resp.Resp.ProvisionalRequeued = int(v)
		if v, err = r.getInt64(); err != nil {
			return resp, err
		}
		resp.Resp.ConfirmedRequeued = int(v)
		if v, err = r.getInt64(); err != nil {
			return resp, err
		}
		resp.Resp.DroppedCanceled = int(v)
		if v, err = r.getInt64(); err != nil {
			return resp, err
		}
		resp.Resp.ScavengeDropped = int(v)
	}
	if err := r.checkDone(); err != nil {
		return resp, err
	}
	return resp, nil
}

// --- QueueItemsByGroup ---

func EncodeQueueItemsByGroupReq(req QueueItemsByGroupReq) ([]byte, error) {
	return appendQueueItemsByGroupReq(nil, req)
}

func appendQueueItemsByGroupReq(dst []byte, req QueueItemsByGroupReq) ([]byte, error) {
	w := newBinWriterInto(dst, queueClientHeaderSize+32+1+queueItemKeyWireSize)
	w.putQueueClientHeader(req.Header)
	w.putBytes16(req.Req.GroupID)
	w.putBytes16(req.Req.GroupScope)
	w.putBool(req.HasAfterCursor)
	w.putItemKey(req.AfterItemIDHash)
	return w.buf, nil
}

func DecodeQueueItemsByGroupReq(b []byte) (QueueItemsByGroupReq, error) {
	r := newBinReader(b)
	var req QueueItemsByGroupReq
	var err error
	if req.Header, err = r.getQueueClientHeader(); err != nil {
		return req, err
	}
	if req.Req.GroupID, err = r.getBytes16(); err != nil {
		return req, err
	}
	if req.Req.GroupScope, err = r.getBytes16(); err != nil {
		return req, err
	}
	if req.HasAfterCursor, err = r.getBool(); err != nil {
		return req, err
	}
	if req.AfterItemIDHash, err = r.getItemKey(); err != nil {
		return req, err
	}
	if err := r.checkDone(); err != nil {
		return req, err
	}
	return req, nil
}

func EncodeQueueItemsByGroupResp(resp QueueItemsByGroupResp) ([]byte, error) {
	if resp.Err.Code != WireErrNone {
		w := newBinWriter(wireErrHint(resp.Err))
		w.putWireError(resp.Err)
		return w.buf, nil
	}
	if uint64(len(resp.Items)) > math.MaxUint32 {
		return nil, fmt.Errorf("%w: items by group count %d exceeds uint32", ErrInvalidMessage, len(resp.Items))
	}
	w := newBinWriter(wireErrHint(resp.Err) + 16 + 1 + 4 + len(resp.Items)*queueGroupJobSummaryWireSize)
	w.putWireError(resp.Err)
	w.putBytes16(resp.GroupID)
	w.putBool(resp.Truncated)
	w.putUint32(uint32(len(resp.Items)))
	for i := range resp.Items {
		w.putGroupJobSummary(resp.Items[i])
	}
	return w.buf, nil
}

func DecodeQueueItemsByGroupResp(b []byte) (QueueItemsByGroupResp, error) {
	r := newBinReader(b)
	var resp QueueItemsByGroupResp
	var err error
	if resp.Err, err = r.getWireError(); err != nil {
		return resp, err
	}
	if resp.Err.Code == WireErrNone {
		if resp.GroupID, err = r.getBytes16(); err != nil {
			return resp, err
		}
		if resp.Truncated, err = r.getBool(); err != nil {
			return resp, err
		}
		n, err := r.getUint32()
		if err != nil {
			return resp, err
		}
		if uint64(n) > uint64(r.remaining()/queueGroupJobSummaryWireSize) || n > math.MaxInt32 {
			return resp, fmt.Errorf("%w: implausible items by group count %d", ErrInvalidMessage, n)
		}
		if n > 0 {
			resp.Items = make([]stqueue.GroupJobSummary, n)
			for i := range n {
				if resp.Items[i], err = r.getGroupJobSummary(); err != nil {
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

// --- QueueStats ---

func EncodeQueueStatsReq(req QueueStatsReq) ([]byte, error) {
	return appendQueueStatsReq(nil, req)
}

func appendQueueStatsReq(dst []byte, req QueueStatsReq) ([]byte, error) {
	w := newBinWriterInto(dst, queueClientHeaderSize)
	w.putQueueClientHeader(req.Header)
	return w.buf, nil
}

func DecodeQueueStatsReq(b []byte) (QueueStatsReq, error) {
	r := newBinReader(b)
	var req QueueStatsReq
	var err error
	if req.Header, err = r.getQueueClientHeader(); err != nil {
		return req, err
	}
	if err := r.checkDone(); err != nil {
		return req, err
	}
	return req, nil
}

func EncodeQueueStatsResp(resp QueueStatsResp) ([]byte, error) {
	hint := wireErrHint(resp.Err)
	if resp.Err.Code == WireErrNone {
		hint += 21 * 8
	}
	w := newBinWriter(hint)
	w.putWireError(resp.Err)
	if resp.Err.Code == WireErrNone {
		s := resp.Stats
		w.putInt64(s.BacklogSize)
		w.putInt64(s.InProgCount)
		w.putInt64(s.ReadyPointerCount)
		w.putInt64(s.ParkedPointerCount)
		w.putInt64(s.HotItemCount)
		w.putInt64(s.L0ItemCount)
		w.putInt64(s.ColdItemCount)
		w.putInt64(s.PendingFinalizeCount)
		w.putInt64(s.AllocatedHotChunks)
		w.putInt64(s.AllocatedHotBytes)
		w.putInt64(int64(s.AdaptiveKHot))
		w.putInt64(s.OverlayBytes)
		w.putUint64(s.CommittedLSN)
		w.putUint64(s.PersistedCommitLSN)
		w.putUint64(s.AppliedLSN)
		w.putUint64(s.CheckpointLSN)
		w.putInt64(s.CanceledGroups)
		w.putInt64(s.CanceledItems)
		w.putInt64(s.CanceledPointers)
		w.putInt64(s.BulkCancelRules)
		w.putInt64(s.ScavengeDropped)
	}
	return w.buf, nil
}

func DecodeQueueStatsResp(b []byte) (QueueStatsResp, error) {
	r := newBinReader(b)
	var resp QueueStatsResp
	var err error
	if resp.Err, err = r.getWireError(); err != nil {
		return resp, err
	}
	if resp.Err.Code == WireErrNone {
		s := &resp.Stats
		if s.BacklogSize, err = r.getInt64(); err != nil {
			return resp, err
		}
		if s.InProgCount, err = r.getInt64(); err != nil {
			return resp, err
		}
		if s.ReadyPointerCount, err = r.getInt64(); err != nil {
			return resp, err
		}
		if s.ParkedPointerCount, err = r.getInt64(); err != nil {
			return resp, err
		}
		if s.HotItemCount, err = r.getInt64(); err != nil {
			return resp, err
		}
		if s.L0ItemCount, err = r.getInt64(); err != nil {
			return resp, err
		}
		if s.ColdItemCount, err = r.getInt64(); err != nil {
			return resp, err
		}
		if s.PendingFinalizeCount, err = r.getInt64(); err != nil {
			return resp, err
		}
		if s.AllocatedHotChunks, err = r.getInt64(); err != nil {
			return resp, err
		}
		if s.AllocatedHotBytes, err = r.getInt64(); err != nil {
			return resp, err
		}
		ak, err := r.getInt64()
		if err != nil {
			return resp, err
		}
		s.AdaptiveKHot = int(ak)
		if s.OverlayBytes, err = r.getInt64(); err != nil {
			return resp, err
		}
		if s.CommittedLSN, err = r.getUint64(); err != nil {
			return resp, err
		}
		if s.PersistedCommitLSN, err = r.getUint64(); err != nil {
			return resp, err
		}
		if s.AppliedLSN, err = r.getUint64(); err != nil {
			return resp, err
		}
		if s.CheckpointLSN, err = r.getUint64(); err != nil {
			return resp, err
		}
		if s.CanceledGroups, err = r.getInt64(); err != nil {
			return resp, err
		}
		if s.CanceledItems, err = r.getInt64(); err != nil {
			return resp, err
		}
		if s.CanceledPointers, err = r.getInt64(); err != nil {
			return resp, err
		}
		if s.BulkCancelRules, err = r.getInt64(); err != nil {
			return resp, err
		}
		if s.ScavengeDropped, err = r.getInt64(); err != nil {
			return resp, err
		}
	}
	if err := r.checkDone(); err != nil {
		return resp, err
	}
	return resp, nil
}

// --- QueueGroupSketches ---

func EncodeQueueGroupSketchesReq(req QueueGroupSketchesReq) ([]byte, error) {
	return appendQueueGroupSketchesReq(nil, req)
}

func appendQueueGroupSketchesReq(dst []byte, req QueueGroupSketchesReq) ([]byte, error) {
	w := newBinWriterInto(dst, queueClientHeaderSize+16)
	w.putQueueClientHeader(req.Header)
	w.putBytes16(req.GroupScope)
	return w.buf, nil
}

func DecodeQueueGroupSketchesReq(b []byte) (QueueGroupSketchesReq, error) {
	r := newBinReader(b)
	var req QueueGroupSketchesReq
	var err error
	if req.Header, err = r.getQueueClientHeader(); err != nil {
		return req, err
	}
	if req.GroupScope, err = r.getBytes16(); err != nil {
		return req, err
	}
	if err := r.checkDone(); err != nil {
		return req, err
	}
	return req, nil
}

func EncodeQueueGroupSketchesResp(resp QueueGroupSketchesResp) ([]byte, error) {
	if resp.Err.Code != WireErrNone {
		w := newBinWriter(wireErrHint(resp.Err))
		w.putWireError(resp.Err)
		return w.buf, nil
	}
	if !resp.Found {
		w := newBinWriter(wireErrHint(resp.Err) + 1)
		w.putWireError(resp.Err)
		w.putBool(false)
		return w.buf, nil
	}
	tkSize, err := topKeySliceWireSize(resp.Snapshot.TopKeys)
	if err != nil {
		return nil, err
	}
	hint := wireErrHint(resp.Err) + 1 + 16 + 2*stqueue.HLLRegisters + 8 + tkSize + 8 + stqueue.DepthHistBins*8 + 8
	w := newBinWriter(hint)
	w.putWireError(resp.Err)
	w.putBool(true)
	w.putBytes16(resp.Snapshot.GroupScope)
	w.putHLLRegs(&resp.Snapshot.HLLCur)
	w.putHLLRegs(&resp.Snapshot.HLLPrev)
	w.putFloat64(resp.Snapshot.EstimatedUniqueKeys)
	w.putTopKeySlice(resp.Snapshot.TopKeys)
	w.putUint64(resp.Snapshot.TotalObserved)
	for i := range stqueue.DepthHistBins {
		w.putUint64(resp.Snapshot.DepthHistogram[i])
	}
	w.putInt64(resp.Snapshot.BacklogSize)
	return w.buf, nil
}

func DecodeQueueGroupSketchesResp(b []byte) (QueueGroupSketchesResp, error) {
	r := newBinReader(b)
	var resp QueueGroupSketchesResp
	var err error
	if resp.Err, err = r.getWireError(); err != nil {
		return resp, err
	}
	if resp.Err.Code == WireErrNone {
		if resp.Found, err = r.getBool(); err != nil {
			return resp, err
		}
		if resp.Found {
			if resp.Snapshot.GroupScope, err = r.getBytes16(); err != nil {
				return resp, err
			}
			if resp.Snapshot.HLLCur, err = r.getHLLRegs(); err != nil {
				return resp, err
			}
			if resp.Snapshot.HLLPrev, err = r.getHLLRegs(); err != nil {
				return resp, err
			}
			if resp.Snapshot.EstimatedUniqueKeys, err = r.getFloat64(); err != nil {
				return resp, err
			}
			if resp.Snapshot.TopKeys, err = r.getTopKeySlice(); err != nil {
				return resp, err
			}
			if resp.Snapshot.TotalObserved, err = r.getUint64(); err != nil {
				return resp, err
			}
			for i := range stqueue.DepthHistBins {
				if resp.Snapshot.DepthHistogram[i], err = r.getUint64(); err != nil {
					return resp, err
				}
			}
			if resp.Snapshot.BacklogSize, err = r.getInt64(); err != nil {
				return resp, err
			}
		}
	}
	if err := r.checkDone(); err != nil {
		return resp, err
	}
	return resp, nil
}

// --- QueueTelemetrySnapshot ---

func EncodeQueueTelemetrySnapshotReq(req QueueTelemetrySnapshotReq) ([]byte, error) {
	return appendQueueTelemetrySnapshotReq(nil, req)
}

func appendQueueTelemetrySnapshotReq(dst []byte, req QueueTelemetrySnapshotReq) ([]byte, error) {
	hint := queueClientHeaderSize + 8 + 8 + 1 + 1 + 1
	if req.Opts.IncludeLatency {
		hint += 1 + 4
	}
	if req.Opts.FilterAccount != nil {
		hint += 16
	}
	if req.Opts.FilterScope != nil {
		hint += queueScopePathWireSize
	}
	w := newBinWriterInto(dst, hint)
	w.putQueueClientHeader(req.Header)
	w.putInt64(req.NowMS)
	w.putInt64(int64(req.Opts.TopN))
	w.putOptBytes16(req.Opts.FilterAccount)
	w.putOptScopePath(req.Opts.FilterScope)
	w.putUint8(req.Opts.FilterLevel)
	if req.Opts.IncludeLatency {
		w.putExtField(queueLatencyTag, nil)
	}
	return w.buf, nil
}

func DecodeQueueTelemetrySnapshotReq(b []byte) (QueueTelemetrySnapshotReq, error) {
	r := newBinReader(b)
	var req QueueTelemetrySnapshotReq
	var err error
	if req.Header, err = r.getQueueClientHeader(); err != nil {
		return req, err
	}
	if req.NowMS, err = r.getInt64(); err != nil {
		return req, err
	}
	topN, err := r.getInt64()
	if err != nil {
		return req, err
	}
	req.Opts.TopN = int(topN)
	if req.Opts.FilterAccount, err = r.getOptBytes16(); err != nil {
		return req, err
	}
	if req.Opts.FilterScope, err = r.getOptScopePath(); err != nil {
		return req, err
	}
	if req.Opts.FilterLevel, err = r.getUint8(); err != nil {
		return req, err
	}
	if _, req.Opts.IncludeLatency, err = r.queueLatencyExtension(); err != nil {
		return req, err
	}
	if err := r.checkDone(); err != nil {
		return req, err
	}
	return req, nil
}

func EncodeQueueTelemetrySnapshotResp(resp QueueTelemetrySnapshotResp) ([]byte, error) {
	return encodeQueueTelemetrySnapshotResp(resp, len(resp.Snapshot.Latency) != 0 || resp.Snapshot.LatencyPartial)
}

func encodeQueueTelemetrySnapshotResp(resp QueueTelemetrySnapshotResp, includeLatency bool) ([]byte, error) {
	if resp.Err.Code != WireErrNone {
		w := newBinWriter(wireErrHint(resp.Err))
		w.putWireError(resp.Err)
		return w.buf, nil
	}
	s := &resp.Snapshot
	if uint64(len(s.TopAccounts)) > math.MaxUint32 ||
		uint64(len(s.TopEnvs)) > math.MaxUint32 ||
		uint64(len(s.TopFunctions)) > math.MaxUint32 ||
		uint64(len(s.TopHotKeys)) > math.MaxUint32 ||
		uint64(len(s.TopDeadClients)) > math.MaxUint32 ||
		uint64(len(s.TopBucketsByDepth)) > math.MaxUint32 ||
		uint64(len(s.TopBucketsByCardinality)) > math.MaxUint32 ||
		uint64(len(s.TopBucketsByBurndown)) > math.MaxUint32 ||
		uint64(len(s.EnvLittlesLaw)) > math.MaxUint32 ||
		uint64(len(s.FunctionLittlesLaw)) > math.MaxUint32 {
		return nil, fmt.Errorf("%w: telemetry snapshot slice count exceeds uint32", ErrInvalidMessage)
	}
	hint := wireErrHint(resp.Err) + 8 + stqueue.HLLRegisters + 8*5 + 5*16*8 + 10*4 +
		len(s.TopAccounts)*queueAccountTrafficWireSize +
		len(s.TopEnvs)*queueEnvTrafficWireSize +
		len(s.TopFunctions)*queueFunctionTrafficWireSize +
		len(s.TopHotKeys)*queueHotKeyTrafficWireSize +
		(len(s.EnvLittlesLaw)+len(s.FunctionLittlesLaw))*queueLittlesLawWireSize
	if includeLatency {
		if len(s.Latency) > MaxQueueBulkResponseBytes/queueScopeLatencyWireSize {
			return nil, fmt.Errorf("%w: too many queue latency scopes", ErrInvalidMessage)
		}
		hint += queueLatencyHeaderWireSize + len(s.Latency)*queueScopeLatencyWireSize
	}
	for i := range s.TopDeadClients {
		if uint64(len(s.TopDeadClients[i].ClientID)) > math.MaxUint32 {
			return nil, fmt.Errorf("%w: client traffic ClientID exceeds uint32", ErrInvalidMessage)
		}
		hint += queueClientTrafficMinWireSize + len(s.TopDeadClients[i].ClientID)
	}
	for _, list := range [][]stqueue.BucketRankingEntry{s.TopBucketsByDepth, s.TopBucketsByCardinality, s.TopBucketsByBurndown} {
		for i := range list {
			sz, err := bucketRankingEntryWireSize(&list[i])
			if err != nil {
				return nil, err
			}
			hint += sz
		}
	}

	w := newBinWriter(hint)
	w.putWireError(resp.Err)
	w.putFloat64(s.WindowSeconds)
	w.putHLLRegs(&s.HLLRegs)
	w.putUint64(s.RollingUniqueKeys)
	w.putInt64(s.BacklogSize)
	w.putInt64(s.InProgCount)
	w.putInt64(s.TotalWIP)
	for i := range 16 {
		w.putInt64(s.BucketDepthBins[i])
	}
	for i := range 16 {
		w.putInt64(s.KeysPerFunctionBins[i])
	}
	w.putInt64(s.MaxFunctionKeys)
	for i := range 16 {
		w.putInt64(s.SystemLatencyBinsMS[i])
	}
	for i := range 16 {
		w.putInt64(s.SojournLatencyBinsMS[i])
	}
	for i := range 16 {
		w.putInt64(s.ExecDurationBinsMS[i])
	}

	w.putUint32(uint32(len(s.TopAccounts)))
	for i := range s.TopAccounts {
		e := &s.TopAccounts[i]
		w.putBytes16(e.AccountID)
		w.putInt64(e.Enqueues)
		w.putInt64(e.Claims)
		w.putInt64(e.Acks)
		w.putInt64(e.Scavenges)
		w.putInt64(e.Parks)
		w.putInt64(e.EstOps)
		w.putInt64(e.EstOpsError)
		w.putInt64(e.Samples)
		w.putFloat64(e.EstEnqueueRPS)
		w.putFloat64(e.EstClaimRPS)
		w.putFloat64(e.EstAckRPS)
		w.putFloat64(e.EstScavengeRPS)
		w.putFloat64(e.EstParkRPS)
	}
	w.putUint32(uint32(len(s.TopEnvs)))
	for i := range s.TopEnvs {
		e := &s.TopEnvs[i]
		w.putBytes16(e.AccountID)
		w.putBytes16(e.EnvID)
		w.putInt64(e.Enqueues)
		w.putInt64(e.Claims)
		w.putInt64(e.Acks)
		w.putInt64(e.Scavenges)
		w.putInt64(e.Parks)
		w.putInt64(e.EstOps)
		w.putInt64(e.EstOpsError)
		w.putInt64(e.Samples)
		w.putFloat64(e.EstEnqueueRPS)
		w.putFloat64(e.EstClaimRPS)
		w.putFloat64(e.EstAckRPS)
		w.putFloat64(e.EstScavengeRPS)
		w.putFloat64(e.EstParkRPS)
	}
	w.putUint32(uint32(len(s.TopFunctions)))
	for i := range s.TopFunctions {
		e := &s.TopFunctions[i]
		w.putScopePath(e.Scope)
		w.putInt64(e.Enqueues)
		w.putInt64(e.Claims)
		w.putInt64(e.Acks)
		w.putInt64(e.Scavenges)
		w.putInt64(e.Parks)
		w.putInt64(e.EstOps)
		w.putInt64(e.EstOpsError)
		w.putInt64(e.Samples)
		w.putFloat64(e.EstEnqueueRPS)
		w.putFloat64(e.EstClaimRPS)
		w.putFloat64(e.EstAckRPS)
		w.putFloat64(e.EstScavengeRPS)
		w.putFloat64(e.EstParkRPS)
	}
	w.putUint32(uint32(len(s.TopHotKeys)))
	for i := range s.TopHotKeys {
		e := &s.TopHotKeys[i]
		w.putPointerKey(e.Pointer)
		w.putInt64(e.Enqueues)
		w.putInt64(e.Claims)
		w.putInt64(e.Acks)
		w.putInt64(e.Scavenges)
		w.putInt64(e.Parks)
		w.putInt64(e.EstOps)
		w.putInt64(e.EstOpsError)
		w.putInt64(e.Samples)
		w.putFloat64(e.EstEnqueueRPS)
		w.putFloat64(e.EstClaimRPS)
		w.putFloat64(e.EstAckRPS)
		w.putFloat64(e.EstScavengeRPS)
		w.putFloat64(e.EstParkRPS)
	}
	w.putUint32(uint32(len(s.TopDeadClients)))
	for i := range s.TopDeadClients {
		e := &s.TopDeadClients[i]
		w.putString(e.ClientID)
		w.putInt64(e.ConfirmedDeaths)
		w.putInt64(e.ProvisionalDeaths)
		w.putInt64(e.StaleTokenRejects)
		w.putInt64(e.EstOps)
		w.putInt64(e.EstOpsError)
		w.putInt64(e.Samples)
		w.putFloat64(e.EstDeathRPS)
		w.putFloat64(e.EstZombieRPS)
	}
	w.putBucketRankingSlice(s.TopBucketsByDepth)
	w.putBucketRankingSlice(s.TopBucketsByCardinality)
	w.putBucketRankingSlice(s.TopBucketsByBurndown)
	w.putLittlesLawSlice(s.EnvLittlesLaw)
	w.putLittlesLawSlice(s.FunctionLittlesLaw)
	// send the extension even when no scopes match.  a missing extension
	// tells the client that this shard cannot report latency.
	if includeLatency {
		w.putUint8(queueLatencyTag)
		w.putExtension(func(w *binWriter) {
			w.putBool(s.LatencyPartial)
			w.putUint32(uint32(len(s.Latency)))
			for i := range s.Latency {
				e := &s.Latency[i]
				w.putScopePath(e.Scope)
				w.putUint8(e.Level)
				for _, h := range []*latency.Histogram{&e.SystemWait, &e.SojournWait, &e.QueueWait, &e.Execution} {
					for _, n := range h.Bins {
						w.putUint32(n)
					}
					w.putUint64(h.Count)
					w.putUint64(h.SumUS)
					w.putUint64(h.MaxUS)
				}
				w.putInt64(e.OldestEligibleAgeMS)
			}
		})
	}
	return w.buf, nil
}

func DecodeQueueTelemetrySnapshotResp(b []byte) (QueueTelemetrySnapshotResp, error) {
	return decodeQueueTelemetrySnapshotResp(b, false)
}

func decodeQueueTelemetrySnapshotResp(b []byte, expectLatency bool) (QueueTelemetrySnapshotResp, error) {
	r := newBinReader(b)
	var resp QueueTelemetrySnapshotResp
	var err error
	if resp.Err, err = r.getWireError(); err != nil {
		return resp, err
	}
	if resp.Err.Code == WireErrNone {
		s := &resp.Snapshot
		if s.WindowSeconds, err = r.getFloat64(); err != nil {
			return resp, err
		}
		if s.HLLRegs, err = r.getHLLRegs(); err != nil {
			return resp, err
		}
		if s.RollingUniqueKeys, err = r.getUint64(); err != nil {
			return resp, err
		}
		if s.BacklogSize, err = r.getInt64(); err != nil {
			return resp, err
		}
		if s.InProgCount, err = r.getInt64(); err != nil {
			return resp, err
		}
		if s.TotalWIP, err = r.getInt64(); err != nil {
			return resp, err
		}
		for i := range 16 {
			if s.BucketDepthBins[i], err = r.getInt64(); err != nil {
				return resp, err
			}
		}
		for i := range 16 {
			if s.KeysPerFunctionBins[i], err = r.getInt64(); err != nil {
				return resp, err
			}
		}
		if s.MaxFunctionKeys, err = r.getInt64(); err != nil {
			return resp, err
		}
		for i := range 16 {
			if s.SystemLatencyBinsMS[i], err = r.getInt64(); err != nil {
				return resp, err
			}
		}
		for i := range 16 {
			if s.SojournLatencyBinsMS[i], err = r.getInt64(); err != nil {
				return resp, err
			}
		}
		for i := range 16 {
			if s.ExecDurationBinsMS[i], err = r.getInt64(); err != nil {
				return resp, err
			}
		}

		n, err := r.getUint32()
		if err != nil {
			return resp, err
		}
		if uint64(n) > uint64(r.remaining()/queueAccountTrafficWireSize) || n > math.MaxInt32 {
			return resp, fmt.Errorf("%w: implausible top accounts count %d", ErrInvalidMessage, n)
		}
		if n > 0 {
			s.TopAccounts = make([]stqueue.AccountTrafficEntry, n)
			for i := range n {
				e := &s.TopAccounts[i]
				if e.AccountID, err = r.getBytes16(); err != nil {
					return resp, err
				}
				if e.Enqueues, err = r.getInt64(); err != nil {
					return resp, err
				}
				if e.Claims, err = r.getInt64(); err != nil {
					return resp, err
				}
				if e.Acks, err = r.getInt64(); err != nil {
					return resp, err
				}
				if e.Scavenges, err = r.getInt64(); err != nil {
					return resp, err
				}
				if e.Parks, err = r.getInt64(); err != nil {
					return resp, err
				}
				if e.EstOps, err = r.getInt64(); err != nil {
					return resp, err
				}
				if e.EstOpsError, err = r.getInt64(); err != nil {
					return resp, err
				}
				if e.Samples, err = r.getInt64(); err != nil {
					return resp, err
				}
				if e.EstEnqueueRPS, err = r.getFloat64(); err != nil {
					return resp, err
				}
				if e.EstClaimRPS, err = r.getFloat64(); err != nil {
					return resp, err
				}
				if e.EstAckRPS, err = r.getFloat64(); err != nil {
					return resp, err
				}
				if e.EstScavengeRPS, err = r.getFloat64(); err != nil {
					return resp, err
				}
				if e.EstParkRPS, err = r.getFloat64(); err != nil {
					return resp, err
				}
			}
		}

		if n, err = r.getUint32(); err != nil {
			return resp, err
		}
		if uint64(n) > uint64(r.remaining()/queueEnvTrafficWireSize) || n > math.MaxInt32 {
			return resp, fmt.Errorf("%w: implausible top envs count %d", ErrInvalidMessage, n)
		}
		if n > 0 {
			s.TopEnvs = make([]stqueue.EnvTrafficEntry, n)
			for i := range n {
				e := &s.TopEnvs[i]
				if e.AccountID, err = r.getBytes16(); err != nil {
					return resp, err
				}
				if e.EnvID, err = r.getBytes16(); err != nil {
					return resp, err
				}
				if e.Enqueues, err = r.getInt64(); err != nil {
					return resp, err
				}
				if e.Claims, err = r.getInt64(); err != nil {
					return resp, err
				}
				if e.Acks, err = r.getInt64(); err != nil {
					return resp, err
				}
				if e.Scavenges, err = r.getInt64(); err != nil {
					return resp, err
				}
				if e.Parks, err = r.getInt64(); err != nil {
					return resp, err
				}
				if e.EstOps, err = r.getInt64(); err != nil {
					return resp, err
				}
				if e.EstOpsError, err = r.getInt64(); err != nil {
					return resp, err
				}
				if e.Samples, err = r.getInt64(); err != nil {
					return resp, err
				}
				if e.EstEnqueueRPS, err = r.getFloat64(); err != nil {
					return resp, err
				}
				if e.EstClaimRPS, err = r.getFloat64(); err != nil {
					return resp, err
				}
				if e.EstAckRPS, err = r.getFloat64(); err != nil {
					return resp, err
				}
				if e.EstScavengeRPS, err = r.getFloat64(); err != nil {
					return resp, err
				}
				if e.EstParkRPS, err = r.getFloat64(); err != nil {
					return resp, err
				}
			}
		}

		if n, err = r.getUint32(); err != nil {
			return resp, err
		}
		if uint64(n) > uint64(r.remaining()/queueFunctionTrafficWireSize) || n > math.MaxInt32 {
			return resp, fmt.Errorf("%w: implausible top functions count %d", ErrInvalidMessage, n)
		}
		if n > 0 {
			s.TopFunctions = make([]stqueue.FunctionTrafficEntry, n)
			for i := range n {
				e := &s.TopFunctions[i]
				if e.Scope, err = r.getScopePath(); err != nil {
					return resp, err
				}
				if e.Enqueues, err = r.getInt64(); err != nil {
					return resp, err
				}
				if e.Claims, err = r.getInt64(); err != nil {
					return resp, err
				}
				if e.Acks, err = r.getInt64(); err != nil {
					return resp, err
				}
				if e.Scavenges, err = r.getInt64(); err != nil {
					return resp, err
				}
				if e.Parks, err = r.getInt64(); err != nil {
					return resp, err
				}
				if e.EstOps, err = r.getInt64(); err != nil {
					return resp, err
				}
				if e.EstOpsError, err = r.getInt64(); err != nil {
					return resp, err
				}
				if e.Samples, err = r.getInt64(); err != nil {
					return resp, err
				}
				if e.EstEnqueueRPS, err = r.getFloat64(); err != nil {
					return resp, err
				}
				if e.EstClaimRPS, err = r.getFloat64(); err != nil {
					return resp, err
				}
				if e.EstAckRPS, err = r.getFloat64(); err != nil {
					return resp, err
				}
				if e.EstScavengeRPS, err = r.getFloat64(); err != nil {
					return resp, err
				}
				if e.EstParkRPS, err = r.getFloat64(); err != nil {
					return resp, err
				}
			}
		}

		if n, err = r.getUint32(); err != nil {
			return resp, err
		}
		if uint64(n) > uint64(r.remaining()/queueHotKeyTrafficWireSize) || n > math.MaxInt32 {
			return resp, fmt.Errorf("%w: implausible top hot keys count %d", ErrInvalidMessage, n)
		}
		if n > 0 {
			s.TopHotKeys = make([]stqueue.HotKeyEntry, n)
			for i := range n {
				e := &s.TopHotKeys[i]
				if e.Pointer, err = r.getPointerKey(); err != nil {
					return resp, err
				}
				if e.Enqueues, err = r.getInt64(); err != nil {
					return resp, err
				}
				if e.Claims, err = r.getInt64(); err != nil {
					return resp, err
				}
				if e.Acks, err = r.getInt64(); err != nil {
					return resp, err
				}
				if e.Scavenges, err = r.getInt64(); err != nil {
					return resp, err
				}
				if e.Parks, err = r.getInt64(); err != nil {
					return resp, err
				}
				if e.EstOps, err = r.getInt64(); err != nil {
					return resp, err
				}
				if e.EstOpsError, err = r.getInt64(); err != nil {
					return resp, err
				}
				if e.Samples, err = r.getInt64(); err != nil {
					return resp, err
				}
				if e.EstEnqueueRPS, err = r.getFloat64(); err != nil {
					return resp, err
				}
				if e.EstClaimRPS, err = r.getFloat64(); err != nil {
					return resp, err
				}
				if e.EstAckRPS, err = r.getFloat64(); err != nil {
					return resp, err
				}
				if e.EstScavengeRPS, err = r.getFloat64(); err != nil {
					return resp, err
				}
				if e.EstParkRPS, err = r.getFloat64(); err != nil {
					return resp, err
				}
			}
		}

		if n, err = r.getUint32(); err != nil {
			return resp, err
		}
		if uint64(n) > uint64(r.remaining()/queueClientTrafficMinWireSize) || n > math.MaxInt32 {
			return resp, fmt.Errorf("%w: implausible top dead clients count %d", ErrInvalidMessage, n)
		}
		if n > 0 {
			s.TopDeadClients = make([]stqueue.ClientTrafficEntry, n)
			for i := range n {
				e := &s.TopDeadClients[i]
				if e.ClientID, err = r.getString(); err != nil {
					return resp, err
				}
				if e.ConfirmedDeaths, err = r.getInt64(); err != nil {
					return resp, err
				}
				if e.ProvisionalDeaths, err = r.getInt64(); err != nil {
					return resp, err
				}
				if e.StaleTokenRejects, err = r.getInt64(); err != nil {
					return resp, err
				}
				if e.EstOps, err = r.getInt64(); err != nil {
					return resp, err
				}
				if e.EstOpsError, err = r.getInt64(); err != nil {
					return resp, err
				}
				if e.Samples, err = r.getInt64(); err != nil {
					return resp, err
				}
				if e.EstDeathRPS, err = r.getFloat64(); err != nil {
					return resp, err
				}
				if e.EstZombieRPS, err = r.getFloat64(); err != nil {
					return resp, err
				}
			}
		}

		if s.TopBucketsByDepth, err = r.getBucketRankingSlice(); err != nil {
			return resp, err
		}
		if s.TopBucketsByCardinality, err = r.getBucketRankingSlice(); err != nil {
			return resp, err
		}
		if s.TopBucketsByBurndown, err = r.getBucketRankingSlice(); err != nil {
			return resp, err
		}
		if s.EnvLittlesLaw, err = r.getLittlesLawSlice(); err != nil {
			return resp, err
		}
		if s.FunctionLittlesLaw, err = r.getLittlesLawSlice(); err != nil {
			return resp, err
		}
		ext, present, err := r.queueLatencyExtension()
		if err != nil {
			return resp, err
		}
		if present {
			if err := ext.readQueueLatency(s); err != nil {
				return resp, err
			}
		} else if expectLatency {
			s.LatencyPartial = true
		}
	}
	if err := r.checkDone(); err != nil {
		return resp, err
	}
	return resp, nil
}

func (r *binReader) queueLatencyExtension() (binReader, bool, error) {
	if r.remaining() == 0 || r.b[r.off] != queueLatencyTag {
		return binReader{}, false, nil
	}
	r.off++
	if r.remaining() == 0 {
		return binReader{}, false, fmt.Errorf("%w: truncated queue latency extension", ErrInvalidMessage)
	}
	return r.readExtension()
}

func (r *binReader) readQueueLatency(s *stqueue.TopKSnapshot) error {
	var err error
	if s.LatencyPartial, err = r.getBool(); err != nil {
		return err
	}
	n, err := r.getUint32()
	if err != nil {
		return err
	}
	if uint64(n) > uint64(min(r.remaining(), MaxQueueBulkResponseBytes)/queueScopeLatencyWireSize) {
		return fmt.Errorf("%w: implausible queue latency scope count %d", ErrInvalidMessage, n)
	}
	if n > 0 {
		s.Latency = make([]stqueue.ScopeLatency, n)
	}
	for i := range s.Latency {
		e := &s.Latency[i]
		if e.Scope, err = r.getScopePath(); err != nil {
			return err
		}
		if e.Level, err = r.getUint8(); err != nil {
			return err
		}
		for _, h := range []*latency.Histogram{&e.SystemWait, &e.SojournWait, &e.QueueWait, &e.Execution} {
			for j := range h.Bins {
				if h.Bins[j], err = r.getUint32(); err != nil {
					return err
				}
			}
			if h.Count, err = r.getUint64(); err != nil {
				return err
			}
			if h.SumUS, err = r.getUint64(); err != nil {
				return err
			}
			if h.MaxUS, err = r.getUint64(); err != nil {
				return err
			}
		}
		if e.OldestEligibleAgeMS, err = r.getInt64(); err != nil {
			return err
		}
	}
	return r.checkDone()
}

// --- QueueClientDeathStats ---

func EncodeQueueClientDeathStatsReq(req QueueClientDeathStatsReq) ([]byte, error) {
	return appendQueueClientDeathStatsReq(nil, req)
}

func appendQueueClientDeathStatsReq(dst []byte, req QueueClientDeathStatsReq) ([]byte, error) {
	w := newBinWriterInto(dst, queueClientHeaderSize)
	w.putQueueClientHeader(req.Header)
	return w.buf, nil
}

func DecodeQueueClientDeathStatsReq(b []byte) (QueueClientDeathStatsReq, error) {
	r := newBinReader(b)
	var req QueueClientDeathStatsReq
	var err error
	if req.Header, err = r.getQueueClientHeader(); err != nil {
		return req, err
	}
	if err := r.checkDone(); err != nil {
		return req, err
	}
	return req, nil
}

func EncodeQueueClientDeathStatsResp(resp QueueClientDeathStatsResp) ([]byte, error) {
	if resp.Err.Code != WireErrNone {
		w := newBinWriter(wireErrHint(resp.Err))
		w.putWireError(resp.Err)
		return w.buf, nil
	}
	s := &resp.Snapshot
	dSize, err := topKeySliceWireSize(s.TopDeadClients)
	if err != nil {
		return nil, err
	}
	pSize, err := topKeySliceWireSize(s.TopProvisionalDeathClients)
	if err != nil {
		return nil, err
	}
	zSize, err := topKeySliceWireSize(s.TopZombieClients)
	if err != nil {
		return nil, err
	}
	if uint64(len(s.Clients)) > math.MaxUint32 {
		return nil, fmt.Errorf("%w: client death entry count %d exceeds uint32", ErrInvalidMessage, len(s.Clients))
	}
	hint := wireErrHint(resp.Err) + dSize + pSize + zSize + 4
	for i := range s.Clients {
		if uint64(len(s.Clients[i].ClientID)) > math.MaxUint32 {
			return nil, fmt.Errorf("%w: client death ClientID exceeds uint32", ErrInvalidMessage)
		}
		hint += queueClientDeathEntryMinWireSize + len(s.Clients[i].ClientID)
	}
	w := newBinWriter(hint)
	w.putWireError(resp.Err)
	w.putTopKeySlice(s.TopDeadClients)
	w.putTopKeySlice(s.TopProvisionalDeathClients)
	w.putTopKeySlice(s.TopZombieClients)
	w.putUint32(uint32(len(s.Clients)))
	for i := range s.Clients {
		c := &s.Clients[i]
		w.putString(c.ClientID)
		w.putUint64(c.ConfirmedDeaths)
		w.putUint64(c.ProvisionalDeaths)
		w.putUint64(c.StaleTokenRejects)
		w.putInt64(c.ActiveLeases)
		w.putInt64(c.LastDeathAtMS)
	}
	return w.buf, nil
}

func DecodeQueueClientDeathStatsResp(b []byte) (QueueClientDeathStatsResp, error) {
	r := newBinReader(b)
	var resp QueueClientDeathStatsResp
	var err error
	if resp.Err, err = r.getWireError(); err != nil {
		return resp, err
	}
	if resp.Err.Code == WireErrNone {
		s := &resp.Snapshot
		if s.TopDeadClients, err = r.getTopKeySlice(); err != nil {
			return resp, err
		}
		if s.TopProvisionalDeathClients, err = r.getTopKeySlice(); err != nil {
			return resp, err
		}
		if s.TopZombieClients, err = r.getTopKeySlice(); err != nil {
			return resp, err
		}
		n, err := r.getUint32()
		if err != nil {
			return resp, err
		}
		if uint64(n) > uint64(r.remaining()/queueClientDeathEntryMinWireSize) || n > math.MaxInt32 {
			return resp, fmt.Errorf("%w: implausible client death entry count %d", ErrInvalidMessage, n)
		}
		if n > 0 {
			s.Clients = make([]stqueue.ClientDeathEntry, n)
			for i := range n {
				c := &s.Clients[i]
				if c.ClientID, err = r.getString(); err != nil {
					return resp, err
				}
				if c.ConfirmedDeaths, err = r.getUint64(); err != nil {
					return resp, err
				}
				if c.ProvisionalDeaths, err = r.getUint64(); err != nil {
					return resp, err
				}
				if c.StaleTokenRejects, err = r.getUint64(); err != nil {
					return resp, err
				}
				if c.ActiveLeases, err = r.getInt64(); err != nil {
					return resp, err
				}
				if c.LastDeathAtMS, err = r.getInt64(); err != nil {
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

// --- QueueInspectBucket ---

func EncodeQueueInspectBucketReq(req QueueInspectBucketReq) ([]byte, error) {
	return appendQueueInspectBucketReq(nil, req)
}

func appendQueueInspectBucketReq(dst []byte, req QueueInspectBucketReq) ([]byte, error) {
	w := newBinWriterInto(dst, queueClientHeaderSize+queuePointerKeyWireSize)
	w.putQueueClientHeader(req.Header)
	w.putPointerKey(req.Pointer)
	return w.buf, nil
}

func DecodeQueueInspectBucketReq(b []byte) (QueueInspectBucketReq, error) {
	r := newBinReader(b)
	var req QueueInspectBucketReq
	var err error
	if req.Header, err = r.getQueueClientHeader(); err != nil {
		return req, err
	}
	if req.Pointer, err = r.getPointerKey(); err != nil {
		return req, err
	}
	if err := r.checkDone(); err != nil {
		return req, err
	}
	return req, nil
}

func EncodeQueueInspectBucketResp(resp QueueInspectBucketResp) ([]byte, error) {
	if resp.Err.Code != WireErrNone {
		w := newBinWriter(wireErrHint(resp.Err))
		w.putWireError(resp.Err)
		return w.buf, nil
	}
	if !resp.Found {
		w := newBinWriter(wireErrHint(resp.Err) + 1)
		w.putWireError(resp.Err)
		w.putBool(false)
		return w.buf, nil
	}
	brSize, err := bucketRankingEntryWireSize(&resp.Inspection.BucketRankingEntry)
	if err != nil {
		return nil, err
	}
	w := newBinWriter(wireErrHint(resp.Err) + 1 + brSize + 2 + 1)
	w.putWireError(resp.Err)
	w.putBool(true)
	w.putBucketInspection(resp.Inspection)
	return w.buf, nil
}

func DecodeQueueInspectBucketResp(b []byte) (QueueInspectBucketResp, error) {
	r := newBinReader(b)
	var resp QueueInspectBucketResp
	var err error
	if resp.Err, err = r.getWireError(); err != nil {
		return resp, err
	}
	if resp.Err.Code == WireErrNone {
		if resp.Found, err = r.getBool(); err != nil {
			return resp, err
		}
		if resp.Found {
			if resp.Inspection, err = r.getBucketInspection(); err != nil {
				return resp, err
			}
		}
	}
	if err := r.checkDone(); err != nil {
		return resp, err
	}
	return resp, nil
}

// --- QueueInspectItem ---

func EncodeQueueInspectItemReq(req QueueInspectItemReq) ([]byte, error) {
	return appendQueueInspectItemReq(nil, req)
}

func appendQueueInspectItemReq(dst []byte, req QueueInspectItemReq) ([]byte, error) {
	hint := queueClientHeaderSize + queueItemKeyWireSize + 1 + 16
	if req.Req.Pointer != nil {
		hint += queuePointerKeyWireSize
	}
	w := newBinWriterInto(dst, hint)
	w.putQueueClientHeader(req.Header)
	w.putItemKey(req.Req.ItemIDHash)
	w.putOptPointerKey(req.Req.Pointer)
	w.putBytes16(req.Req.GroupScope)
	return w.buf, nil
}

func DecodeQueueInspectItemReq(b []byte) (QueueInspectItemReq, error) {
	r := newBinReader(b)
	var req QueueInspectItemReq
	var err error
	if req.Header, err = r.getQueueClientHeader(); err != nil {
		return req, err
	}
	if req.Req.ItemIDHash, err = r.getItemKey(); err != nil {
		return req, err
	}
	if req.Req.Pointer, err = r.getOptPointerKey(); err != nil {
		return req, err
	}
	if req.Req.GroupScope, err = r.getBytes16(); err != nil {
		return req, err
	}
	if err := r.checkDone(); err != nil {
		return req, err
	}
	return req, nil
}

func EncodeQueueInspectItemResp(resp QueueInspectItemResp) ([]byte, error) {
	if resp.Err.Code != WireErrNone {
		w := newBinWriter(wireErrHint(resp.Err))
		w.putWireError(resp.Err)
		return w.buf, nil
	}
	ins := &resp.Inspection
	if err := validateStoredItemFields(&ins.Item); err != nil {
		return nil, err
	}
	brSize, err := bucketRankingEntryWireSize(&ins.Bucket.BucketRankingEntry)
	if err != nil {
		return nil, err
	}
	if uint64(len(ins.ETASource)) > math.MaxUint32 {
		return nil, fmt.Errorf("%w: inspect item ETASource exceeds uint32", ErrInvalidMessage)
	}
	hint := wireErrHint(resp.Err) + queueStoredItemWireSize(&ins.Item) + brSize + 3 + 8 + 1 + 8 + 8*3 + 1 + 4 + len(ins.ETASource)
	w := newBinWriter(hint)
	w.putWireError(resp.Err)
	w.putStoredItem(ins.Item)
	w.putBucketInspection(ins.Bucket)
	w.putInt64(ins.Position)
	w.putBool(ins.PositionExact)
	w.putInt64(ins.ScheduledWaitMS)
	w.putFloat64(ins.EstQueueWaitSec)
	w.putFloat64(ins.EstStartETASec)
	w.putFloat64(ins.EstFinishETASec)
	w.putBool(ins.ETAKnown)
	w.putString(ins.ETASource)
	return w.buf, nil
}

func DecodeQueueInspectItemResp(b []byte) (QueueInspectItemResp, error) {
	r := newBinReader(b)
	var resp QueueInspectItemResp
	var err error
	if resp.Err, err = r.getWireError(); err != nil {
		return resp, err
	}
	if resp.Err.Code == WireErrNone {
		ins := &resp.Inspection
		if ins.Item, err = r.getStoredItem(); err != nil {
			return resp, err
		}
		if ins.Bucket, err = r.getBucketInspection(); err != nil {
			return resp, err
		}
		if ins.Position, err = r.getInt64(); err != nil {
			return resp, err
		}
		if ins.PositionExact, err = r.getBool(); err != nil {
			return resp, err
		}
		if ins.ScheduledWaitMS, err = r.getInt64(); err != nil {
			return resp, err
		}
		if ins.EstQueueWaitSec, err = r.getFloat64(); err != nil {
			return resp, err
		}
		if ins.EstStartETASec, err = r.getFloat64(); err != nil {
			return resp, err
		}
		if ins.EstFinishETASec, err = r.getFloat64(); err != nil {
			return resp, err
		}
		if ins.ETAKnown, err = r.getBool(); err != nil {
			return resp, err
		}
		if ins.ETASource, err = r.getString(); err != nil {
			return resp, err
		}
	}
	if err := r.checkDone(); err != nil {
		return resp, err
	}
	return resp, nil
}

// --- QueueSetScopePriority ---

func EncodeQueueSetScopePriorityReq(req QueueSetScopePriorityReq) ([]byte, error) {
	return appendQueueSetScopePriorityReq(nil, req)
}

func appendQueueSetScopePriorityReq(dst []byte, req QueueSetScopePriorityReq) ([]byte, error) {
	w := newBinWriterInto(dst, queueClientHeaderSize+1+16+queuePointerKeyWireSize+2+8+1)
	w.putQueueClientHeader(req.Header)
	w.putUint8(req.Req.Level)
	w.putBytes16(req.Req.ScopeID)
	w.putPointerKey(req.Req.Pointer)
	w.putUint16(req.Req.Priority)
	w.putUint64(req.Req.Version)
	w.putBool(req.Req.Explicit)
	return w.buf, nil
}

func DecodeQueueSetScopePriorityReq(b []byte) (QueueSetScopePriorityReq, error) {
	r := newBinReader(b)
	var req QueueSetScopePriorityReq
	var err error
	if req.Header, err = r.getQueueClientHeader(); err != nil {
		return req, err
	}
	if req.Req.Level, err = r.getUint8(); err != nil {
		return req, err
	}
	if req.Req.ScopeID, err = r.getBytes16(); err != nil {
		return req, err
	}
	if req.Req.Pointer, err = r.getPointerKey(); err != nil {
		return req, err
	}
	if req.Req.Priority, err = r.getUint16(); err != nil {
		return req, err
	}
	if req.Req.Version, err = r.getUint64(); err != nil {
		return req, err
	}
	if req.Req.Explicit, err = r.getBool(); err != nil {
		return req, err
	}
	if err := r.checkDone(); err != nil {
		return req, err
	}
	return req, nil
}

func EncodeQueueSetScopePriorityResp(resp QueueSetScopePriorityResp) ([]byte, error) {
	w := newBinWriter(wireErrHint(resp.Err))
	w.putWireError(resp.Err)
	return w.buf, nil
}

func DecodeQueueSetScopePriorityResp(b []byte) (QueueSetScopePriorityResp, error) {
	r := newBinReader(b)
	var resp QueueSetScopePriorityResp
	var err error
	if resp.Err, err = r.getWireError(); err != nil {
		return resp, err
	}
	if err := r.checkDone(); err != nil {
		return resp, err
	}
	return resp, nil
}

// --- QueuePauseScope ---

func EncodeQueuePauseScopeReq(req QueuePauseScopeReq) ([]byte, error) {
	return appendQueuePauseScopeReq(nil, req)
}

func appendQueuePauseScopeReq(dst []byte, req QueuePauseScopeReq) ([]byte, error) {
	w := newBinWriterInto(dst, queueClientHeaderSize+1+16+8)
	w.putQueueClientHeader(req.Header)
	w.putUint8(req.Req.Level)
	w.putBytes16(req.Req.ScopeID)
	w.putUint64(req.Req.Version)
	return w.buf, nil
}

func DecodeQueuePauseScopeReq(b []byte) (QueuePauseScopeReq, error) {
	r := newBinReader(b)
	var req QueuePauseScopeReq
	var err error
	if req.Header, err = r.getQueueClientHeader(); err != nil {
		return req, err
	}
	if req.Req.Level, err = r.getUint8(); err != nil {
		return req, err
	}
	if req.Req.ScopeID, err = r.getBytes16(); err != nil {
		return req, err
	}
	if req.Req.Version, err = r.getUint64(); err != nil {
		return req, err
	}
	if err := r.checkDone(); err != nil {
		return req, err
	}
	return req, nil
}

func EncodeQueuePauseScopeResp(resp QueuePauseScopeResp) ([]byte, error) {
	w := newBinWriter(wireErrHint(resp.Err))
	w.putWireError(resp.Err)
	return w.buf, nil
}

func DecodeQueuePauseScopeResp(b []byte) (QueuePauseScopeResp, error) {
	r := newBinReader(b)
	var resp QueuePauseScopeResp
	var err error
	if resp.Err, err = r.getWireError(); err != nil {
		return resp, err
	}
	if err := r.checkDone(); err != nil {
		return resp, err
	}
	return resp, nil
}

// --- QueueUnpauseScope ---

func EncodeQueueUnpauseScopeReq(req QueueUnpauseScopeReq) ([]byte, error) {
	return appendQueueUnpauseScopeReq(nil, req)
}

func appendQueueUnpauseScopeReq(dst []byte, req QueueUnpauseScopeReq) ([]byte, error) {
	w := newBinWriterInto(dst, queueClientHeaderSize+1+16+8)
	w.putQueueClientHeader(req.Header)
	w.putUint8(req.Req.Level)
	w.putBytes16(req.Req.ScopeID)
	w.putUint64(req.Req.Version)
	return w.buf, nil
}

func DecodeQueueUnpauseScopeReq(b []byte) (QueueUnpauseScopeReq, error) {
	r := newBinReader(b)
	var req QueueUnpauseScopeReq
	var err error
	if req.Header, err = r.getQueueClientHeader(); err != nil {
		return req, err
	}
	if req.Req.Level, err = r.getUint8(); err != nil {
		return req, err
	}
	if req.Req.ScopeID, err = r.getBytes16(); err != nil {
		return req, err
	}
	if req.Req.Version, err = r.getUint64(); err != nil {
		return req, err
	}
	if err := r.checkDone(); err != nil {
		return req, err
	}
	return req, nil
}

func EncodeQueueUnpauseScopeResp(resp QueueUnpauseScopeResp) ([]byte, error) {
	w := newBinWriter(wireErrHint(resp.Err))
	w.putWireError(resp.Err)
	return w.buf, nil
}

func DecodeQueueUnpauseScopeResp(b []byte) (QueueUnpauseScopeResp, error) {
	r := newBinReader(b)
	var resp QueueUnpauseScopeResp
	var err error
	if resp.Err, err = r.getWireError(); err != nil {
		return resp, err
	}
	if err := r.checkDone(); err != nil {
		return resp, err
	}
	return resp, nil
}

// --- QueueIsScopePaused ---

func EncodeQueueIsScopePausedReq(req QueueIsScopePausedReq) ([]byte, error) {
	return appendQueueIsScopePausedReq(nil, req)
}

func appendQueueIsScopePausedReq(dst []byte, req QueueIsScopePausedReq) ([]byte, error) {
	w := newBinWriterInto(dst, queueClientHeaderSize+1+16)
	w.putQueueClientHeader(req.Header)
	w.putUint8(req.Level)
	w.putBytes16(req.ScopeID)
	return w.buf, nil
}

func DecodeQueueIsScopePausedReq(b []byte) (QueueIsScopePausedReq, error) {
	r := newBinReader(b)
	var req QueueIsScopePausedReq
	var err error
	if req.Header, err = r.getQueueClientHeader(); err != nil {
		return req, err
	}
	if req.Level, err = r.getUint8(); err != nil {
		return req, err
	}
	if req.ScopeID, err = r.getBytes16(); err != nil {
		return req, err
	}
	if err := r.checkDone(); err != nil {
		return req, err
	}
	return req, nil
}

func EncodeQueueIsScopePausedResp(resp QueueIsScopePausedResp) ([]byte, error) {
	hint := wireErrHint(resp.Err)
	if resp.Err.Code == WireErrNone {
		hint++
	}
	w := newBinWriter(hint)
	w.putWireError(resp.Err)
	if resp.Err.Code == WireErrNone {
		w.putBool(resp.Paused)
	}
	return w.buf, nil
}

func DecodeQueueIsScopePausedResp(b []byte) (QueueIsScopePausedResp, error) {
	r := newBinReader(b)
	var resp QueueIsScopePausedResp
	var err error
	if resp.Err, err = r.getWireError(); err != nil {
		return resp, err
	}
	if resp.Err.Code == WireErrNone {
		if resp.Paused, err = r.getBool(); err != nil {
			return resp, err
		}
	}
	if err := r.checkDone(); err != nil {
		return resp, err
	}
	return resp, nil
}

// --- QueueGetItem ---

func EncodeQueueGetItemReq(req QueueGetItemReq) ([]byte, error) {
	return appendQueueGetItemReq(nil, req)
}

func appendQueueGetItemReq(dst []byte, req QueueGetItemReq) ([]byte, error) {
	hint := queueClientHeaderSize + queueItemKeyWireSize + 1 + 16
	if req.Req.Pointer != nil {
		hint += queuePointerKeyWireSize
	}
	w := newBinWriterInto(dst, hint)
	w.putQueueClientHeader(req.Header)
	w.putItemKey(req.Req.ItemIDHash)
	w.putOptPointerKey(req.Req.Pointer)
	w.putBytes16(req.Req.GroupScope)
	return w.buf, nil
}

func DecodeQueueGetItemReq(b []byte) (QueueGetItemReq, error) {
	r := newBinReader(b)
	var req QueueGetItemReq
	var err error
	if req.Header, err = r.getQueueClientHeader(); err != nil {
		return req, err
	}
	if req.Req.ItemIDHash, err = r.getItemKey(); err != nil {
		return req, err
	}
	if req.Req.Pointer, err = r.getOptPointerKey(); err != nil {
		return req, err
	}
	if req.Req.GroupScope, err = r.getBytes16(); err != nil {
		return req, err
	}
	if err := r.checkDone(); err != nil {
		return req, err
	}
	return req, nil
}

func EncodeQueueGetItemResp(resp QueueGetItemResp) ([]byte, error) {
	if resp.Err.Code != WireErrNone {
		w := newBinWriter(wireErrHint(resp.Err))
		w.putWireError(resp.Err)
		return w.buf, nil
	}
	if err := validateStoredItemFields(&resp.Item); err != nil {
		return nil, err
	}
	w := newBinWriter(wireErrHint(resp.Err) + queueStoredItemWireSize(&resp.Item))
	w.putWireError(resp.Err)
	w.putStoredItem(resp.Item)
	return w.buf, nil
}

func DecodeQueueGetItemResp(b []byte) (QueueGetItemResp, error) {
	r := newBinReader(b)
	var resp QueueGetItemResp
	var err error
	if resp.Err, err = r.getWireError(); err != nil {
		return resp, err
	}
	if resp.Err.Code == WireErrNone {
		if resp.Item, err = r.getStoredItem(); err != nil {
			return resp, err
		}
	}
	if err := r.checkDone(); err != nil {
		return resp, err
	}
	return resp, nil
}

// --- QueuePeekPointer ---

func EncodeQueuePeekPointerReq(req QueuePeekPointerReq) ([]byte, error) {
	return appendQueuePeekPointerReq(nil, req)
}

func appendQueuePeekPointerReq(dst []byte, req QueuePeekPointerReq) ([]byte, error) {
	w := newBinWriterInto(dst, queueClientHeaderSize+queuePointerKeyWireSize+24+1+8+queueItemKeyWireSize)
	w.putQueueClientHeader(req.Header)
	w.putPointerKey(req.Req.Pointer)
	w.putInt64(req.Req.FromMS)
	w.putInt64(req.Req.UntilMS)
	w.putInt64(int64(req.Req.MaxItems))
	w.putBool(req.Req.HasAfterCursor)
	w.putInt64(req.Req.AfterAtMS)
	w.putItemKey(req.Req.AfterItemIDHash)
	return w.buf, nil
}

func DecodeQueuePeekPointerReq(b []byte) (QueuePeekPointerReq, error) {
	r := newBinReader(b)
	var req QueuePeekPointerReq
	var err error
	if req.Header, err = r.getQueueClientHeader(); err != nil {
		return req, err
	}
	if req.Req.Pointer, err = r.getPointerKey(); err != nil {
		return req, err
	}
	if req.Req.FromMS, err = r.getInt64(); err != nil {
		return req, err
	}
	if req.Req.UntilMS, err = r.getInt64(); err != nil {
		return req, err
	}
	maxItems, err := r.getInt64()
	if err != nil {
		return req, err
	}
	req.Req.MaxItems = int(maxItems)
	if req.Req.HasAfterCursor, err = r.getBool(); err != nil {
		return req, err
	}
	if req.Req.AfterAtMS, err = r.getInt64(); err != nil {
		return req, err
	}
	if req.Req.AfterItemIDHash, err = r.getItemKey(); err != nil {
		return req, err
	}
	if err := r.checkDone(); err != nil {
		return req, err
	}
	return req, nil
}

func EncodeQueuePeekPointerResp(resp QueuePeekPointerResp) ([]byte, error) {
	if resp.Err.Code != WireErrNone {
		w := newBinWriter(wireErrHint(resp.Err))
		w.putWireError(resp.Err)
		return w.buf, nil
	}
	if uint64(len(resp.Items)) > math.MaxUint32 {
		return nil, fmt.Errorf("%w: peek pointer item count %d exceeds uint32", ErrInvalidMessage, len(resp.Items))
	}
	hint := wireErrHint(resp.Err) + 1 + 4
	for i := range resp.Items {
		if err := validateStoredItemFields(&resp.Items[i]); err != nil {
			return nil, err
		}
		hint += queueStoredItemWireSize(&resp.Items[i])
	}
	w := newBinWriter(hint)
	w.putWireError(resp.Err)
	w.putBool(resp.Truncated)
	w.putUint32(uint32(len(resp.Items)))
	for i := range resp.Items {
		w.putStoredItem(resp.Items[i])
	}
	return w.buf, nil
}

func DecodeQueuePeekPointerResp(b []byte) (QueuePeekPointerResp, error) {
	r := newBinReader(b)
	var resp QueuePeekPointerResp
	var err error
	if resp.Err, err = r.getWireError(); err != nil {
		return resp, err
	}
	if resp.Err.Code == WireErrNone {
		if resp.Truncated, err = r.getBool(); err != nil {
			return resp, err
		}
		n, err := r.getUint32()
		if err != nil {
			return resp, err
		}
		if uint64(n) > uint64(r.remaining()/queueStoredItemMinWireSize) || n > math.MaxInt32 {
			return resp, fmt.Errorf("%w: implausible peek pointer item count %d", ErrInvalidMessage, n)
		}
		if n > 0 {
			resp.Items = make([]stqueue.StoredItem, n)
			for i := range n {
				if resp.Items[i], err = r.getStoredItem(); err != nil {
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

// --- QueueScopeStats ---

func EncodeQueueScopeStatsReq(req QueueScopeStatsReq) ([]byte, error) {
	return appendQueueScopeStatsReq(nil, req)
}

func appendQueueScopeStatsReq(dst []byte, req QueueScopeStatsReq) ([]byte, error) {
	w := newBinWriterInto(dst, queueClientHeaderSize+queueScopePathWireSize+1)
	w.putQueueClientHeader(req.Header)
	w.putScopePath(req.Scope)
	w.putUint8(req.Level)
	return w.buf, nil
}

func DecodeQueueScopeStatsReq(b []byte) (QueueScopeStatsReq, error) {
	r := newBinReader(b)
	var req QueueScopeStatsReq
	var err error
	if req.Header, err = r.getQueueClientHeader(); err != nil {
		return req, err
	}
	if req.Scope, err = r.getScopePath(); err != nil {
		return req, err
	}
	if req.Level, err = r.getUint8(); err != nil {
		return req, err
	}
	if err := r.checkDone(); err != nil {
		return req, err
	}
	return req, nil
}

func EncodeQueueScopeStatsResp(resp QueueScopeStatsResp) ([]byte, error) {
	hint := wireErrHint(resp.Err)
	if resp.Err.Code == WireErrNone {
		hint += 6 * 8
	}
	w := newBinWriter(hint)
	w.putWireError(resp.Err)
	if resp.Err.Code == WireErrNone {
		w.putInt64(resp.Stats.ReadyCount)
		w.putInt64(resp.Stats.FutureCount)
		w.putInt64(resp.Stats.InProgCount)
		w.putInt64(resp.Stats.ParkedCount)
		w.putInt64(resp.Stats.ColdCount)
		w.putInt64(resp.Stats.PointerCount)
	}
	return w.buf, nil
}

func DecodeQueueScopeStatsResp(b []byte) (QueueScopeStatsResp, error) {
	r := newBinReader(b)
	var resp QueueScopeStatsResp
	var err error
	if resp.Err, err = r.getWireError(); err != nil {
		return resp, err
	}
	if resp.Err.Code == WireErrNone {
		if resp.Stats.ReadyCount, err = r.getInt64(); err != nil {
			return resp, err
		}
		if resp.Stats.FutureCount, err = r.getInt64(); err != nil {
			return resp, err
		}
		if resp.Stats.InProgCount, err = r.getInt64(); err != nil {
			return resp, err
		}
		if resp.Stats.ParkedCount, err = r.getInt64(); err != nil {
			return resp, err
		}
		if resp.Stats.ColdCount, err = r.getInt64(); err != nil {
			return resp, err
		}
		if resp.Stats.PointerCount, err = r.getInt64(); err != nil {
			return resp, err
		}
	}
	if err := r.checkDone(); err != nil {
		return resp, err
	}
	return resp, nil
}

// --- QueueListPointers ---

func EncodeQueueListPointersReq(req QueueListPointersReq) ([]byte, error) {
	return appendQueueListPointersReq(nil, req)
}

func appendQueueListPointersReq(dst []byte, req QueueListPointersReq) ([]byte, error) {
	w := newBinWriterInto(dst, queueClientHeaderSize+queueScopePathWireSize+1+1+16)
	w.putQueueClientHeader(req.Header)
	w.putScopePath(req.Scope)
	w.putUint8(req.Level)
	w.putBool(req.HasAfterCursor)
	w.putBytes16(req.AfterPointerHash)
	return w.buf, nil
}

func DecodeQueueListPointersReq(b []byte) (QueueListPointersReq, error) {
	r := newBinReader(b)
	var req QueueListPointersReq
	var err error
	if req.Header, err = r.getQueueClientHeader(); err != nil {
		return req, err
	}
	if req.Scope, err = r.getScopePath(); err != nil {
		return req, err
	}
	if req.Level, err = r.getUint8(); err != nil {
		return req, err
	}
	if req.HasAfterCursor, err = r.getBool(); err != nil {
		return req, err
	}
	if req.AfterPointerHash, err = r.getBytes16(); err != nil {
		return req, err
	}
	if err := r.checkDone(); err != nil {
		return req, err
	}
	return req, nil
}

func EncodeQueueListPointersResp(resp QueueListPointersResp) ([]byte, error) {
	if resp.Err.Code != WireErrNone {
		w := newBinWriter(wireErrHint(resp.Err))
		w.putWireError(resp.Err)
		return w.buf, nil
	}
	if uint64(len(resp.Pointers)) > math.MaxUint32 {
		return nil, fmt.Errorf("%w: list pointers count %d exceeds uint32", ErrInvalidMessage, len(resp.Pointers))
	}
	w := newBinWriter(wireErrHint(resp.Err) + 1 + 4 + len(resp.Pointers)*queuePointerSummaryWireSize)
	w.putWireError(resp.Err)
	w.putBool(resp.Truncated)
	w.putUint32(uint32(len(resp.Pointers)))
	for i := range resp.Pointers {
		w.putPointerSummary(resp.Pointers[i])
	}
	return w.buf, nil
}

func DecodeQueueListPointersResp(b []byte) (QueueListPointersResp, error) {
	r := newBinReader(b)
	var resp QueueListPointersResp
	var err error
	if resp.Err, err = r.getWireError(); err != nil {
		return resp, err
	}
	if resp.Err.Code == WireErrNone {
		if resp.Truncated, err = r.getBool(); err != nil {
			return resp, err
		}
		n, err := r.getUint32()
		if err != nil {
			return resp, err
		}
		if uint64(n) > uint64(r.remaining()/queuePointerSummaryWireSize) || n > math.MaxInt32 {
			return resp, fmt.Errorf("%w: implausible list pointers count %d", ErrInvalidMessage, n)
		}
		if n > 0 {
			resp.Pointers = make([]stqueue.PointerSummary, n)
			for i := range n {
				if resp.Pointers[i], err = r.getPointerSummary(); err != nil {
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

// --- QueueReadyPointers ---

func EncodeQueueReadyPointersReq(req QueueReadyPointersReq) ([]byte, error) {
	return appendQueueReadyPointersReq(nil, req)
}

func appendQueueReadyPointersReq(dst []byte, req QueueReadyPointersReq) ([]byte, error) {
	w := newBinWriterInto(dst, queueClientHeaderSize+1+16)
	w.putQueueClientHeader(req.Header)
	w.putBool(req.HasAfterCursor)
	w.putBytes16(req.AfterPointerHash)
	return w.buf, nil
}

func DecodeQueueReadyPointersReq(b []byte) (QueueReadyPointersReq, error) {
	r := newBinReader(b)
	var req QueueReadyPointersReq
	var err error
	if req.Header, err = r.getQueueClientHeader(); err != nil {
		return req, err
	}
	if req.HasAfterCursor, err = r.getBool(); err != nil {
		return req, err
	}
	if req.AfterPointerHash, err = r.getBytes16(); err != nil {
		return req, err
	}
	if err := r.checkDone(); err != nil {
		return req, err
	}
	return req, nil
}

func EncodeQueueReadyPointersResp(resp QueueReadyPointersResp) ([]byte, error) {
	if resp.Err.Code != WireErrNone {
		w := newBinWriter(wireErrHint(resp.Err))
		w.putWireError(resp.Err)
		return w.buf, nil
	}
	if uint64(len(resp.Events)) > math.MaxUint32 {
		return nil, fmt.Errorf("%w: ready pointers count %d exceeds uint32", ErrInvalidMessage, len(resp.Events))
	}
	w := newBinWriter(wireErrHint(resp.Err) + 1 + 4 + len(resp.Events)*queueReadyEventWireSize)
	w.putWireError(resp.Err)
	w.putBool(resp.Truncated)
	w.putUint32(uint32(len(resp.Events)))
	for i := range resp.Events {
		w.putReadyEvent(resp.Events[i])
	}
	return w.buf, nil
}

func DecodeQueueReadyPointersResp(b []byte) (QueueReadyPointersResp, error) {
	r := newBinReader(b)
	var resp QueueReadyPointersResp
	var err error
	if resp.Err, err = r.getWireError(); err != nil {
		return resp, err
	}
	if resp.Err.Code == WireErrNone {
		if resp.Truncated, err = r.getBool(); err != nil {
			return resp, err
		}
		n, err := r.getUint32()
		if err != nil {
			return resp, err
		}
		if uint64(n) > uint64(r.remaining()/queueReadyEventWireSize) || n > math.MaxInt32 {
			return resp, fmt.Errorf("%w: implausible ready pointers count %d", ErrInvalidMessage, n)
		}
		if n > 0 {
			resp.Events = make([]stqueue.ReadyEvent, n)
			for i := range n {
				if resp.Events[i], err = r.getReadyEvent(); err != nil {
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

// --- QueueMutateItemByID ---

func EncodeQueueMutateItemByIDReq(req QueueMutateItemByIDReq) ([]byte, error) {
	return appendQueueMutateItemByIDReq(nil, req)
}

func appendQueueMutateItemByIDReq(dst []byte, req QueueMutateItemByIDReq) ([]byte, error) {
	hint := queueClientHeaderSize + queueItemKeyWireSize + 1 + 16 + 1 + 8 + 1 + 8 + 1 + 1
	if req.Req.Pointer != nil {
		hint += queuePointerKeyWireSize
	}
	w := newBinWriterInto(dst, hint)
	w.putQueueClientHeader(req.Header)
	w.putItemKey(req.Req.ItemIDHash)
	w.putOptPointerKey(req.Req.Pointer)
	w.putBytes16(req.Req.GroupScope)
	w.putBool(req.Req.Delete)
	w.putInt64(req.Req.IdempotencyTTLMS)
	w.putBool(req.Req.HasAtMS)
	w.putInt64(req.Req.NewAtMS)
	w.putBool(req.Req.ResetAttempt)
	w.putBool(req.Req.UnleasedOnly)
	return w.buf, nil
}

func DecodeQueueMutateItemByIDReq(b []byte) (QueueMutateItemByIDReq, error) {
	r := newBinReader(b)
	var req QueueMutateItemByIDReq
	var err error
	if req.Header, err = r.getQueueClientHeader(); err != nil {
		return req, err
	}
	if req.Req.ItemIDHash, err = r.getItemKey(); err != nil {
		return req, err
	}
	if req.Req.Pointer, err = r.getOptPointerKey(); err != nil {
		return req, err
	}
	if req.Req.GroupScope, err = r.getBytes16(); err != nil {
		return req, err
	}
	if req.Req.Delete, err = r.getBool(); err != nil {
		return req, err
	}
	if req.Req.IdempotencyTTLMS, err = r.getInt64(); err != nil {
		return req, err
	}
	if req.Req.HasAtMS, err = r.getBool(); err != nil {
		return req, err
	}
	if req.Req.NewAtMS, err = r.getInt64(); err != nil {
		return req, err
	}
	if req.Req.ResetAttempt, err = r.getBool(); err != nil {
		return req, err
	}
	if req.Req.UnleasedOnly, err = r.getBool(); err != nil {
		return req, err
	}
	if err := r.checkDone(); err != nil {
		return req, err
	}
	return req, nil
}

func EncodeQueueMutateItemByIDResp(resp QueueMutateItemByIDResp) ([]byte, error) {
	w := newBinWriter(wireErrHint(resp.Err))
	w.putWireError(resp.Err)
	return w.buf, nil
}

func DecodeQueueMutateItemByIDResp(b []byte) (QueueMutateItemByIDResp, error) {
	r := newBinReader(b)
	var resp QueueMutateItemByIDResp
	var err error
	if resp.Err, err = r.getWireError(); err != nil {
		return resp, err
	}
	if err := r.checkDone(); err != nil {
		return resp, err
	}
	return resp, nil
}

// --- QueueGetSingleton ---

func EncodeQueueGetSingletonReq(req QueueGetSingletonReq) ([]byte, error) {
	return appendQueueGetSingletonReq(nil, req)
}

func appendQueueGetSingletonReq(dst []byte, req QueueGetSingletonReq) ([]byte, error) {
	w := newBinWriterInto(dst, queueClientHeaderSize+16+16)
	w.putQueueClientHeader(req.Header)
	w.putBytes16(req.ScopeL4)
	w.putBytes16(req.KeyHash)
	return w.buf, nil
}

func DecodeQueueGetSingletonReq(b []byte) (QueueGetSingletonReq, error) {
	r := newBinReader(b)
	var req QueueGetSingletonReq
	var err error
	if req.Header, err = r.getQueueClientHeader(); err != nil {
		return req, err
	}
	if req.ScopeL4, err = r.getBytes16(); err != nil {
		return req, err
	}
	if req.KeyHash, err = r.getBytes16(); err != nil {
		return req, err
	}
	if err := r.checkDone(); err != nil {
		return req, err
	}
	return req, nil
}

func EncodeQueueGetSingletonResp(resp QueueGetSingletonResp) ([]byte, error) {
	hint := wireErrHint(resp.Err)
	if resp.Err.Code == WireErrNone {
		hint += 1 + 16
	}
	w := newBinWriter(hint)
	w.putWireError(resp.Err)
	if resp.Err.Code != WireErrNone {
		return w.buf, nil
	}
	w.putBool(resp.Found)
	if resp.Found {
		w.putBytes16(resp.GroupID)
	}
	return w.buf, nil
}

func DecodeQueueGetSingletonResp(b []byte) (QueueGetSingletonResp, error) {
	r := newBinReader(b)
	var resp QueueGetSingletonResp
	var err error
	if resp.Err, err = r.getWireError(); err != nil {
		return resp, err
	}
	if resp.Err.Code != WireErrNone {
		if err := r.checkDone(); err != nil {
			return resp, err
		}
		return resp, nil
	}
	if resp.Found, err = r.getBool(); err != nil {
		return resp, err
	}
	if resp.Found {
		if resp.GroupID, err = r.getBytes16(); err != nil {
			return resp, err
		}
	}
	if err := r.checkDone(); err != nil {
		return resp, err
	}
	return resp, nil
}

// --- QueueReleaseSingleton ---

func EncodeQueueReleaseSingletonReq(req QueueReleaseSingletonReq) ([]byte, error) {
	return appendQueueReleaseSingletonReq(nil, req)
}

func appendQueueReleaseSingletonReq(dst []byte, req QueueReleaseSingletonReq) ([]byte, error) {
	w := newBinWriterInto(dst, queueClientHeaderSize+16+16+16)
	w.putQueueClientHeader(req.Header)
	w.putBytes16(req.Req.ScopeL4)
	w.putBytes16(req.Req.KeyHash)
	w.putBytes16(req.Req.ExpectedGroupID)
	return w.buf, nil
}

func DecodeQueueReleaseSingletonReq(b []byte) (QueueReleaseSingletonReq, error) {
	r := newBinReader(b)
	var req QueueReleaseSingletonReq
	var err error
	if req.Header, err = r.getQueueClientHeader(); err != nil {
		return req, err
	}
	if req.Req.ScopeL4, err = r.getBytes16(); err != nil {
		return req, err
	}
	if req.Req.KeyHash, err = r.getBytes16(); err != nil {
		return req, err
	}
	if req.Req.ExpectedGroupID, err = r.getBytes16(); err != nil {
		return req, err
	}
	if err := r.checkDone(); err != nil {
		return req, err
	}
	return req, nil
}

func EncodeQueueReleaseSingletonResp(resp QueueReleaseSingletonResp) ([]byte, error) {
	hint := wireErrHint(resp.Err)
	if resp.Err.Code == WireErrNone {
		hint += 1 + 16
	}
	w := newBinWriter(hint)
	w.putWireError(resp.Err)
	if resp.Err.Code != WireErrNone {
		return w.buf, nil
	}
	w.putBool(resp.Released)
	if resp.Released {
		w.putBytes16(resp.PrevGroupID)
	}
	return w.buf, nil
}

func DecodeQueueReleaseSingletonResp(b []byte) (QueueReleaseSingletonResp, error) {
	r := newBinReader(b)
	var resp QueueReleaseSingletonResp
	var err error
	if resp.Err, err = r.getWireError(); err != nil {
		return resp, err
	}
	if resp.Err.Code != WireErrNone {
		if err := r.checkDone(); err != nil {
			return resp, err
		}
		return resp, nil
	}
	if resp.Released, err = r.getBool(); err != nil {
		return resp, err
	}
	if resp.Released {
		if resp.PrevGroupID, err = r.getBytes16(); err != nil {
			return resp, err
		}
	}
	if err := r.checkDone(); err != nil {
		return resp, err
	}
	return resp, nil
}

// --- QueueInspectRun ---

func EncodeQueueInspectRunReq(req QueueInspectRunReq) ([]byte, error) {
	return appendQueueInspectRunReq(nil, req)
}

func appendQueueInspectRunReq(dst []byte, req QueueInspectRunReq) ([]byte, error) {
	w := newBinWriterInto(dst, queueClientHeaderSize+16+16)
	w.putQueueClientHeader(req.Header)
	w.putBytes16(req.ScopeL4)
	w.putBytes16(req.GroupID)
	return w.buf, nil
}

func DecodeQueueInspectRunReq(b []byte) (QueueInspectRunReq, error) {
	r := newBinReader(b)
	var req QueueInspectRunReq
	var err error
	if req.Header, err = r.getQueueClientHeader(); err != nil {
		return req, err
	}
	if req.ScopeL4, err = r.getBytes16(); err != nil {
		return req, err
	}
	if req.GroupID, err = r.getBytes16(); err != nil {
		return req, err
	}
	if err := r.checkDone(); err != nil {
		return req, err
	}
	return req, nil
}

func EncodeQueueInspectRunResp(resp QueueInspectRunResp) ([]byte, error) {
	hint := wireErrHint(resp.Err)
	if resp.Err.Code == WireErrNone {
		hint += 4 + 1 + 1 + 1
	}
	w := newBinWriter(hint)
	w.putWireError(resp.Err)
	if resp.Err.Code != WireErrNone {
		return w.buf, nil
	}
	w.putUint32(resp.Resp.NormalJobs)
	w.putBool(resp.Resp.Finalizing)
	w.putBool(resp.Resp.Tracked)
	w.putBool(resp.Resp.HasSingleton)
	return w.buf, nil
}

func DecodeQueueInspectRunResp(b []byte) (QueueInspectRunResp, error) {
	r := newBinReader(b)
	var resp QueueInspectRunResp
	var err error
	if resp.Err, err = r.getWireError(); err != nil {
		return resp, err
	}
	if resp.Err.Code != WireErrNone {
		if err := r.checkDone(); err != nil {
			return resp, err
		}
		return resp, nil
	}
	if resp.Resp.NormalJobs, err = r.getUint32(); err != nil {
		return resp, err
	}
	if resp.Resp.Finalizing, err = r.getBool(); err != nil {
		return resp, err
	}
	if resp.Resp.Tracked, err = r.getBool(); err != nil {
		return resp, err
	}
	if resp.Resp.HasSingleton, err = r.getBool(); err != nil {
		return resp, err
	}
	if err := r.checkDone(); err != nil {
		return resp, err
	}
	return resp, nil
}

// --- QueueConfirmLeaseBatch ---

func (w *binWriter) putConfirmLeaseReq(req stqueue.ConfirmLeaseReq) {
	w.putItemKey(req.ItemIDHash)
	w.putUint64(req.LeaseToken)
	w.putLogicalLeaseToken(req.LogicalToken)
	w.putInt64(req.LeaseTTLMS)
	w.putString(req.ClientID)
}

func (r *binReader) getConfirmLeaseReq() (stqueue.ConfirmLeaseReq, error) {
	var req stqueue.ConfirmLeaseReq
	var err error
	if req.ItemIDHash, err = r.getItemKey(); err != nil {
		return req, err
	}
	if req.LeaseToken, err = r.getUint64(); err != nil {
		return req, err
	}
	if req.LogicalToken, err = r.getLogicalLeaseToken(); err != nil {
		return req, err
	}
	if req.LeaseTTLMS, err = r.getInt64(); err != nil {
		return req, err
	}
	if req.ClientID, err = r.getString(); err != nil {
		return req, err
	}
	return req, nil
}

// EncodeQueueConfirmLeaseBatchReq encodes QueueConfirmLeaseBatchReq to compact binary form.
func EncodeQueueConfirmLeaseBatchReq(req QueueConfirmLeaseBatchReq) ([]byte, error) {
	return appendQueueConfirmLeaseBatchReq(nil, req)
}

func appendQueueConfirmLeaseBatchReq(dst []byte, req QueueConfirmLeaseBatchReq) ([]byte, error) {
	if uint64(len(req.Req.Items)) > math.MaxUint32 {
		return nil, fmt.Errorf("%w: queue confirm lease batch count exceeds uint32", ErrInvalidMessage)
	}
	hint := queueClientHeaderSize + 4 + 1
	for i := range req.Req.Items {
		if uint64(len(req.Req.Items[i].ClientID)) > math.MaxUint32 {
			return nil, fmt.Errorf("%w: queue confirm lease batch item ClientID exceeds uint32", ErrInvalidMessage)
		}
		if err := validateLogicalLeaseTokenWire(req.Req.Items[i].LogicalToken); err != nil {
			return nil, err
		}
		hint += queueConfirmLeaseMinWireSize + len(req.Req.Items[i].ClientID)
	}
	if req.Req.Park != nil {
		hint += stqueue.PointerKeyWireLen + 16
	}
	w := newBinWriterInto(dst, hint)
	w.putQueueClientHeader(req.Header)
	w.putUint32(uint32(len(req.Req.Items)))
	for i := range req.Req.Items {
		w.putConfirmLeaseReq(req.Req.Items[i])
	}
	if req.Req.Park != nil {
		w.putBool(true)
		w.putPointerKey(req.Req.Park.Pointer)
		w.putInt64(req.Req.Park.WakeAtMS)
		w.putInt64(req.Req.Park.TTLMS)
	} else {
		w.putBool(false)
	}
	return w.buf, nil
}

// DecodeQueueConfirmLeaseBatchReq decodes QueueConfirmLeaseBatchReq from binary bytes.
func DecodeQueueConfirmLeaseBatchReq(b []byte) (QueueConfirmLeaseBatchReq, error) {
	r := newBinReader(b)
	var req QueueConfirmLeaseBatchReq
	var err error
	if req.Header, err = r.getQueueClientHeader(); err != nil {
		return req, err
	}
	n, err := r.getUint32()
	if err != nil {
		return req, err
	}
	if uint64(n) > uint64(r.remaining()/queueConfirmLeaseMinWireSize) || n > math.MaxInt32 {
		return req, fmt.Errorf("%w: queue confirm lease batch item count %d exceeds remaining %d", ErrInvalidMessage, n, r.remaining())
	}
	if n > 0 {
		req.Req.Items = make([]stqueue.ConfirmLeaseReq, int(n))
		for i := range req.Req.Items {
			if req.Req.Items[i], err = r.getConfirmLeaseReq(); err != nil {
				return req, err
			}
		}
	}
	hasPark, err := r.getBool()
	if err != nil {
		return req, err
	}
	if hasPark {
		var p stqueue.ConfirmLeasePark
		if p.Pointer, err = r.getPointerKey(); err != nil {
			return req, err
		}
		if p.WakeAtMS, err = r.getInt64(); err != nil {
			return req, err
		}
		if p.TTLMS, err = r.getInt64(); err != nil {
			return req, err
		}
		req.Req.Park = &p
	}
	if err := r.checkDone(); err != nil {
		return req, err
	}
	return req, nil
}

// EncodeQueueConfirmLeaseBatchResp encodes QueueConfirmLeaseBatchResp to compact binary form.
func EncodeQueueConfirmLeaseBatchResp(resp QueueConfirmLeaseBatchResp) ([]byte, error) {
	return appendQueueConfirmLeaseBatchResp(nil, resp)
}

func queueConfirmLeaseBatchRespHint(resp *QueueConfirmLeaseBatchResp) (int, error) {
	hint := wireErrHint(resp.Err)
	if resp.Err.Code == WireErrNone {
		if uint64(len(resp.Results)) > math.MaxUint32 {
			return 0, fmt.Errorf("%w: queue confirm lease batch result count exceeds uint32", ErrInvalidMessage)
		}
		hint += 4
		for i := range resp.Results {
			hint += wireErrHint(resp.Results[i].Err)
			if resp.Results[i].Err.Code == WireErrNone {
				hint += 8
			}
		}
	}
	return hint, nil
}

func appendQueueConfirmLeaseBatchResp(dst []byte, resp QueueConfirmLeaseBatchResp) ([]byte, error) {
	hint, err := queueConfirmLeaseBatchRespHint(&resp)
	if err != nil {
		return nil, err
	}
	return appendQueueConfirmLeaseBatchRespWithHint(dst, resp, hint), nil
}

func appendQueueConfirmLeaseBatchRespWithHint(dst []byte, resp QueueConfirmLeaseBatchResp, hint int) []byte {
	w := newBinWriterInto(dst, hint)
	w.putWireError(resp.Err)
	if resp.Err.Code == WireErrNone {
		w.putUint32(uint32(len(resp.Results)))
		for i := range resp.Results {
			w.putWireError(resp.Results[i].Err)
			if resp.Results[i].Err.Code == WireErrNone {
				w.putInt64(resp.Results[i].LeaseExpiresAtMS)
			}
		}
	}
	return w.buf
}

func encodeQueueConfirmLeaseBatchRespMaybePooled(poolResp bool, resp QueueConfirmLeaseBatchResp) ([]byte, *[]byte, error) {
	hint, err := queueConfirmLeaseBatchRespHint(&resp)
	if err != nil {
		return nil, nil, err
	}
	if !poolResp {
		return appendQueueConfirmLeaseBatchRespWithHint(nil, resp, hint), nil, nil
	}
	bp := acquireBinBuf(hint)
	b := appendQueueConfirmLeaseBatchRespWithHint((*bp)[:0], resp, hint)
	*bp = b
	return b, bp, nil
}

// DecodeQueueConfirmLeaseBatchResp decodes QueueConfirmLeaseBatchResp from binary bytes.
func DecodeQueueConfirmLeaseBatchResp(b []byte) (QueueConfirmLeaseBatchResp, error) {
	r := newBinReader(b)
	var resp QueueConfirmLeaseBatchResp
	var err error
	if resp.Err, err = r.getWireError(); err != nil {
		return resp, err
	}
	if resp.Err.Code == WireErrNone {
		n, err := r.getUint32()
		if err != nil {
			return resp, err
		}
		if uint64(n) > uint64(r.remaining()/queueConfirmBatchItemMinWireSize) || n > math.MaxInt32 {
			return resp, fmt.Errorf("%w: queue confirm lease batch result count %d exceeds remaining %d", ErrInvalidMessage, n, r.remaining())
		}
		if n > 0 {
			resp.Results = make([]QueueConfirmLeaseBatchItemResp, int(n))
			for i := range resp.Results {
				if resp.Results[i].Err, err = r.getWireError(); err != nil {
					return resp, err
				}
				if resp.Results[i].Err.Code == WireErrNone {
					if resp.Results[i].LeaseExpiresAtMS, err = r.getInt64(); err != nil {
						return resp, err
					}
				}
			}
		}
	}
	if err := r.checkDone(); err != nil {
		return resp, err
	}
	return resp, nil
}

// --- QueueAckLeaseBatch ---

// EncodeQueueAckLeaseBatchReq encodes QueueAckLeaseBatchReq to compact binary form.
func EncodeQueueAckLeaseBatchReq(req QueueAckLeaseBatchReq) ([]byte, error) {
	return appendQueueAckLeaseBatchReq(nil, req)
}

func appendQueueAckLeaseBatchReq(dst []byte, req QueueAckLeaseBatchReq) ([]byte, error) {
	if uint64(len(req.Req.Items)) > math.MaxUint32 {
		return nil, fmt.Errorf("%w: queue ack lease batch count exceeds uint32", ErrInvalidMessage)
	}
	hint := queueClientHeaderSize + 4
	for i := range req.Req.Items {
		if uint64(len(req.Req.Items[i].ClientID)) > math.MaxUint32 {
			return nil, fmt.Errorf("%w: queue ack lease batch item ClientID exceeds uint32", ErrInvalidMessage)
		}
		if err := validateLogicalLeaseTokenWire(req.Req.Items[i].LogicalToken); err != nil {
			return nil, err
		}
		hint += queueAckLeaseMinWireSize + len(req.Req.Items[i].ClientID)
	}
	w := newBinWriterInto(dst, hint)
	w.putQueueClientHeader(req.Header)
	w.putUint32(uint32(len(req.Req.Items)))
	for i := range req.Req.Items {
		w.putAckLeaseReq(req.Req.Items[i])
	}
	return w.buf, nil
}

// DecodeQueueAckLeaseBatchReq decodes QueueAckLeaseBatchReq from binary bytes.
func DecodeQueueAckLeaseBatchReq(b []byte) (QueueAckLeaseBatchReq, error) {
	r := newBinReader(b)
	var req QueueAckLeaseBatchReq
	var err error
	if req.Header, err = r.getQueueClientHeader(); err != nil {
		return req, err
	}
	n, err := r.getUint32()
	if err != nil {
		return req, err
	}
	if uint64(n) > uint64(r.remaining()/queueAckLeaseMinWireSize) || n > math.MaxInt32 {
		return req, fmt.Errorf("%w: queue ack lease batch item count %d exceeds remaining %d", ErrInvalidMessage, n, r.remaining())
	}
	if n > 0 {
		req.Req.Items = make([]stqueue.AckLeaseReq, int(n))
		for i := range req.Req.Items {
			if req.Req.Items[i], err = r.getAckLeaseReq(); err != nil {
				return req, err
			}
		}
	}
	if err := r.checkDone(); err != nil {
		return req, err
	}
	return req, nil
}

// EncodeQueueAckLeaseBatchResp encodes QueueAckLeaseBatchResp to compact binary form.
func EncodeQueueAckLeaseBatchResp(resp QueueAckLeaseBatchResp) ([]byte, error) {
	return appendQueueAckLeaseBatchResp(nil, resp)
}

func queueAckLeaseBatchRespHint(resp *QueueAckLeaseBatchResp) (int, error) {
	hint := wireErrHint(resp.Err)
	if resp.Err.Code == WireErrNone {
		if uint64(len(resp.Results)) > math.MaxUint32 {
			return 0, fmt.Errorf("%w: queue ack lease batch result count exceeds uint32", ErrInvalidMessage)
		}
		hint += 4
		for i := range resp.Results {
			hint += wireErrHint(resp.Results[i].Err)
		}
	}
	return hint, nil
}

func appendQueueAckLeaseBatchResp(dst []byte, resp QueueAckLeaseBatchResp) ([]byte, error) {
	hint, err := queueAckLeaseBatchRespHint(&resp)
	if err != nil {
		return nil, err
	}
	return appendQueueAckLeaseBatchRespWithHint(dst, resp, hint), nil
}

func appendQueueAckLeaseBatchRespWithHint(dst []byte, resp QueueAckLeaseBatchResp, hint int) []byte {
	w := newBinWriterInto(dst, hint)
	w.putWireError(resp.Err)
	if resp.Err.Code == WireErrNone {
		w.putUint32(uint32(len(resp.Results)))
		for i := range resp.Results {
			w.putWireError(resp.Results[i].Err)
		}
	}
	return w.buf
}

func encodeQueueAckLeaseBatchRespMaybePooled(poolResp bool, resp QueueAckLeaseBatchResp) ([]byte, *[]byte, error) {
	hint, err := queueAckLeaseBatchRespHint(&resp)
	if err != nil {
		return nil, nil, err
	}
	if !poolResp {
		return appendQueueAckLeaseBatchRespWithHint(nil, resp, hint), nil, nil
	}
	bp := acquireBinBuf(hint)
	b := appendQueueAckLeaseBatchRespWithHint((*bp)[:0], resp, hint)
	*bp = b
	return b, bp, nil
}

// DecodeQueueAckLeaseBatchResp decodes QueueAckLeaseBatchResp from binary bytes.
func DecodeQueueAckLeaseBatchResp(b []byte) (QueueAckLeaseBatchResp, error) {
	r := newBinReader(b)
	var resp QueueAckLeaseBatchResp
	var err error
	if resp.Err, err = r.getWireError(); err != nil {
		return resp, err
	}
	if resp.Err.Code == WireErrNone {
		n, err := r.getUint32()
		if err != nil {
			return resp, err
		}
		if uint64(n) > uint64(r.remaining()/queueAckBatchItemMinWireSize) || n > math.MaxInt32 {
			return resp, fmt.Errorf("%w: queue ack lease batch result count %d exceeds remaining %d", ErrInvalidMessage, n, r.remaining())
		}
		if n > 0 {
			resp.Results = make([]QueueAckLeaseBatchItemResp, int(n))
			for i := range resp.Results {
				if resp.Results[i].Err, err = r.getWireError(); err != nil {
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

// --- QueueClaimWorkNode ---

// EncodeQueueClaimWorkNodeReq encodes QueueClaimWorkNodeReq to compact binary
// form, storing Req.MaxWait as MaxWaitMS (int64 milliseconds).
func EncodeQueueClaimWorkNodeReq(req QueueClaimWorkNodeReq) ([]byte, error) {
	return appendQueueClaimWorkNodeReq(nil, req)
}

func appendQueueClaimWorkNodeReq(dst []byte, req QueueClaimWorkNodeReq) ([]byte, error) {
	if uint64(len(req.Req.ClientID)) > math.MaxUint32 {
		return nil, fmt.Errorf("%w: queue claim work node ClientID exceeds uint32", ErrInvalidMessage)
	}
	if uint64(len(req.Req.ShardIDs)) > math.MaxUint32 {
		return nil, fmt.Errorf("%w: queue claim work node ShardIDs count exceeds uint32", ErrInvalidMessage)
	}
	hint := queueClientHeaderSize + 16 + 8 + 4 + len(req.Req.ClientID) + 8 + 8 + 1 + 8 + 8 + 4 + 4*len(req.Req.ShardIDs)
	w := newBinWriterInto(dst, hint)
	w.putQueueClientHeader(req.Header)
	w.putBytes16(req.Req.OwnerID)
	w.putUint64(req.Req.Seq)
	w.putString(req.Req.ClientID)
	w.putInt64(int64(req.Req.MaxItems))
	w.putInt64(req.Req.LeaseTTLMS)
	w.putBool(req.Req.Provisional)
	w.putInt64(req.Req.LookaheadMS)
	w.putInt64(req.Req.MaxWait.Milliseconds())
	w.putUint32(uint32(len(req.Req.ShardIDs)))
	for _, sid := range req.Req.ShardIDs {
		w.putUint32(sid)
	}
	return w.buf, nil
}

// DecodeQueueClaimWorkNodeReq decodes QueueClaimWorkNodeReq from binary bytes.
func DecodeQueueClaimWorkNodeReq(b []byte) (QueueClaimWorkNodeReq, error) {
	r := newBinReader(b)
	var req QueueClaimWorkNodeReq
	var err error
	if req.Header, err = r.getQueueClientHeader(); err != nil {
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
		return req, fmt.Errorf("%w: queue claim work node MaxWaitMS %d overflows duration", ErrInvalidMessage, maxWaitMS)
	}
	req.Req.MaxWait = time.Duration(maxWaitMS) * time.Millisecond
	nShards, err := r.getUint32()
	if err != nil {
		return req, err
	}
	if uint64(nShards) > uint64(r.remaining()/4) || nShards > math.MaxInt32 {
		return req, fmt.Errorf("%w: implausible queue claim work node shard count %d", ErrInvalidMessage, nShards)
	}
	if nShards > 0 {
		req.Req.ShardIDs = make([]uint32, int(nShards))
		for i := range req.Req.ShardIDs {
			if req.Req.ShardIDs[i], err = r.getUint32(); err != nil {
				return req, err
			}
		}
	}
	if err := r.checkDone(); err != nil {
		return req, err
	}
	return req, nil
}

// EncodeQueueClaimWorkNodeResp encodes QueueClaimWorkNodeResp to compact binary form.
func EncodeQueueClaimWorkNodeResp(resp QueueClaimWorkNodeResp) ([]byte, error) {
	return appendQueueClaimWorkNodeResp(nil, resp)
}

func queueClaimWorkNodeRespHint(resp *QueueClaimWorkNodeResp) (int, error) {
	if resp.Err.Code != WireErrNone {
		return wireErrHint(resp.Err), nil
	}
	if uint64(len(resp.Resp.Resp.Items)) > math.MaxUint32 {
		return 0, fmt.Errorf("%w: queue claim work node item count %d exceeds uint32", ErrInvalidMessage, len(resp.Resp.Resp.Items))
	}
	hint := wireErrHint(resp.Err) + 4 + 8 + 4 + queuePointerKeyWireSize + 8 + 8 + 2 + 4
	for i := range resp.Resp.Resp.Items {
		it := &resp.Resp.Resp.Items[i]
		if uint64(len(it.ItemID)) > math.MaxUint32 ||
			uint64(len(it.ConstraintKeys)) > math.MaxUint32 ||
			uint64(len(it.Payload)) > math.MaxUint32 ||
			uint64(len(it.ClientID)) > math.MaxUint32 {
			return 0, fmt.Errorf("%w: queue claimed item field exceeds uint32", ErrInvalidMessage)
		}
		if err := validateLogicalLeaseTokenWire(it.LogicalToken); err != nil {
			return 0, err
		}
		hint += queueClaimedItemMinWireSize + len(it.ItemID) + len(it.ConstraintKeys) + len(it.Payload) + len(it.ClientID)
	}
	return hint, nil
}

func appendQueueClaimWorkNodeResp(dst []byte, resp QueueClaimWorkNodeResp) ([]byte, error) {
	hint, err := queueClaimWorkNodeRespHint(&resp)
	if err != nil {
		return nil, err
	}
	return appendQueueClaimWorkNodeRespWithHint(dst, resp, hint), nil
}

func appendQueueClaimWorkNodeRespWithHint(dst []byte, resp QueueClaimWorkNodeResp, hint int) []byte {
	w := newBinWriterInto(dst, hint)
	w.putWireError(resp.Err)
	if resp.Err.Code != WireErrNone {
		return w.buf
	}
	w.putUint32(resp.Resp.ShardID)
	w.putInt64(resp.Resp.NextWakeMS)
	w.putUint32(resp.Resp.PrimaryShardCount)
	w.putPointerKey(resp.Resp.Resp.Pointer)
	w.putInt64(resp.Resp.Resp.RemainingCount)
	w.putInt64(resp.Resp.Resp.NextAtMS)
	w.putUint16(resp.Resp.Resp.Priority)
	w.putUint32(uint32(len(resp.Resp.Resp.Items)))
	for i := range resp.Resp.Resp.Items {
		w.putClaimedItem(resp.Resp.Resp.Items[i])
	}
	return w.buf
}

func encodeQueueClaimWorkNodeRespMaybePooled(poolResp bool, resp QueueClaimWorkNodeResp) ([]byte, *[]byte, error) {
	hint, err := queueClaimWorkNodeRespHint(&resp)
	if err != nil {
		return nil, nil, err
	}
	if !poolResp {
		return appendQueueClaimWorkNodeRespWithHint(nil, resp, hint), nil, nil
	}
	bp := acquireBinBuf(hint)
	b := appendQueueClaimWorkNodeRespWithHint((*bp)[:0], resp, hint)
	*bp = b
	return b, bp, nil
}

// DecodeQueueClaimWorkNodeResp decodes QueueClaimWorkNodeResp from binary bytes.
func DecodeQueueClaimWorkNodeResp(b []byte) (QueueClaimWorkNodeResp, error) {
	r := newBinReader(b)
	var resp QueueClaimWorkNodeResp
	var err error
	if resp.Err, err = r.getWireError(); err != nil {
		return resp, err
	}
	if resp.Err.Code == WireErrNone {
		if resp.Resp.ShardID, err = r.getUint32(); err != nil {
			return resp, err
		}
		if resp.Resp.NextWakeMS, err = r.getInt64(); err != nil {
			return resp, err
		}
		if resp.Resp.PrimaryShardCount, err = r.getUint32(); err != nil {
			return resp, err
		}
		if resp.Resp.Resp.Pointer, err = r.getPointerKey(); err != nil {
			return resp, err
		}
		if resp.Resp.Resp.RemainingCount, err = r.getInt64(); err != nil {
			return resp, err
		}
		if resp.Resp.Resp.NextAtMS, err = r.getInt64(); err != nil {
			return resp, err
		}
		if resp.Resp.Resp.Priority, err = r.getUint16(); err != nil {
			return resp, err
		}
		n, err := r.getUint32()
		if err != nil {
			return resp, err
		}
		if uint64(n) > uint64(r.remaining()/queueClaimedItemMinWireSize) || n > math.MaxInt32 {
			return resp, fmt.Errorf("%w: implausible queue claim work node item count %d", ErrInvalidMessage, n)
		}
		if n > 0 {
			resp.Resp.Resp.Items = make([]stqueue.ClaimedItem, n)
			for i := range n {
				if resp.Resp.Resp.Items[i], err = r.getClaimedItem(); err != nil {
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

// --- QueueEnqueueBatch ---

func validateEnqueueBatchItemFields(r *stqueue.EnqueueReq) error {
	if len(r.ItemID) == 0 || len(r.ItemID) > stqueue.MaxItemIDBytes {
		return fmt.Errorf("%w: queue enqueue batch ItemID length %d must be in [1, %d]: %w",
			ErrInvalidMessage, len(r.ItemID), stqueue.MaxItemIDBytes, stqueue.ErrInvalidArg)
	}
	if len(r.ConstraintKeys) > stqueue.MaxConstraintKeysBytes {
		return fmt.Errorf("%w: queue enqueue batch ConstraintKeys length %d exceeds max %d: %w",
			ErrInvalidMessage, len(r.ConstraintKeys), stqueue.MaxConstraintKeysBytes, stqueue.ErrInvalidArg)
	}
	if len(r.Payload) > stqueue.MaxItemPayloadBytes {
		return fmt.Errorf("%w: queue enqueue batch Payload length %d exceeds max %d: %w",
			ErrInvalidMessage, len(r.Payload), stqueue.MaxItemPayloadBytes, stqueue.ErrInvalidArg)
	}
	if uint64(len(r.KeySample)) > uint64(tcp.MaxBulkFrameBytes) {
		return fmt.Errorf("%w: queue enqueue batch KeySample length %d exceeds max %d: %w",
			ErrInvalidMessage, len(r.KeySample), tcp.MaxBulkFrameBytes, stqueue.ErrInvalidArg)
	}
	return nil
}

func (r *binReader) getBoundedBytesWithBorrow(maxLen int, borrow bool, label string) ([]byte, error) {
	n, err := r.getUint32()
	if err != nil {
		return nil, err
	}
	if uint64(n) > uint64(maxLen) {
		return nil, fmt.Errorf("%w: %s length %d exceeds max %d", ErrInvalidMessage, label, n, maxLen)
	}
	if uint64(n) > uint64(r.remaining()) {
		return nil, fmt.Errorf("%w: truncated %s len=%d rem=%d", ErrInvalidMessage, label, n, r.remaining())
	}
	if n == 0 {
		return nil, nil
	}
	if borrow {
		out := r.b[r.off : r.off+int(n) : r.off+int(n)]
		r.off += int(n)
		return out, nil
	}
	out := make([]byte, int(n))
	copy(out, r.b[r.off:r.off+int(n)])
	r.off += int(n)
	return out, nil
}

func (r *binReader) getEnqueueBatchItemWithBorrow(borrow bool) (stqueue.EnqueueReq, error) {
	var req stqueue.EnqueueReq
	var err error
	if req.Pointer, err = r.getPointerKey(); err != nil {
		return req, err
	}
	if req.ItemID, err = r.getBoundedBytesWithBorrow(stqueue.MaxItemIDBytes, borrow, "queue enqueue batch ItemID"); err != nil {
		return req, err
	}
	if len(req.ItemID) == 0 {
		return req, fmt.Errorf("%w: queue enqueue batch ItemID must not be empty", ErrInvalidMessage)
	}
	if req.GroupID, err = r.getBytes16(); err != nil {
		return req, err
	}
	if req.AtMS, err = r.getInt64(); err != nil {
		return req, err
	}
	if req.Flags, err = r.getUint16(); err != nil {
		return req, err
	}
	if req.Attempt, err = r.getUint32(); err != nil {
		return req, err
	}
	if req.PointerFlags, err = r.getUint16(); err != nil {
		return req, err
	}
	if req.Sequential, err = r.getBool(); err != nil {
		return req, err
	}
	if req.ConstraintKeys, err = r.getBoundedBytesWithBorrow(stqueue.MaxConstraintKeysBytes, borrow, "queue enqueue batch ConstraintKeys"); err != nil {
		return req, err
	}
	if req.Payload, err = r.getBoundedBytesWithBorrow(stqueue.MaxItemPayloadBytes, borrow, "queue enqueue batch Payload"); err != nil {
		return req, err
	}
	if req.RawKeyHash, err = r.getUint64(); err != nil {
		return req, err
	}
	if req.KeySample, err = r.getBoundedBytesWithBorrow(tcp.MaxBulkFrameBytes, borrow, "queue enqueue batch KeySample"); err != nil {
		return req, err
	}
	if req.PriorityHint, err = r.getUint16(); err != nil {
		return req, err
	}
	if req.PriorityVersion, err = r.getUint64(); err != nil {
		return req, err
	}
	if req.PriorityScopeLevel, err = r.getUint8(); err != nil {
		return req, err
	}
	if req.SingletonKeyHash, err = r.getBytes16(); err != nil {
		return req, err
	}
	if req.HasSingletonKey, err = r.getBool(); err != nil {
		return req, err
	}
	flags, err := r.getUint8()
	if err != nil {
		return req, err
	}
	req.TrackSingleton = flags&queueEnqueueFlagTrackSingleton != 0
	req.FinalizeOnEmpty = flags&queueEnqueueFlagFinalizeOnEmpty != 0
	return req, nil
}

// EncodeQueueEnqueueBatchReq encodes QueueEnqueueBatchReq to compact binary form.
func EncodeQueueEnqueueBatchReq(req QueueEnqueueBatchReq) ([]byte, error) {
	return appendQueueEnqueueBatchReq(nil, req)
}

func appendQueueEnqueueBatchReq(dst []byte, req QueueEnqueueBatchReq) ([]byte, error) {
	if len(req.Items) == 0 || len(req.Items) > MaxEnqueueBatchItems {
		return nil, fmt.Errorf("%w: queue enqueue batch item count %d must be in [1, %d]: %w",
			ErrInvalidMessage, len(req.Items), MaxEnqueueBatchItems, stqueue.ErrInvalidArg)
	}
	total := uint64(queueClientHeaderSize) + 4
	for i := range req.Items {
		it := &req.Items[i]
		if err := validateEnqueueBatchItemFields(it); err != nil {
			return nil, err
		}
		itemBytes := uint64(queueEnqueueReqMinWireSize) +
			uint64(len(it.ItemID)) +
			uint64(len(it.ConstraintKeys)) +
			uint64(len(it.Payload)) +
			uint64(len(it.KeySample))
		if itemBytes > uint64(tcp.MaxBulkFrameBytes) || total > uint64(tcp.MaxBulkFrameBytes)-itemBytes {
			return nil, fmt.Errorf("%w: queue enqueue batch request exceeds max bulk frame size %d: %w: %w",
				ErrInvalidMessage, tcp.MaxBulkFrameBytes, tcp.ErrFrameTooLarge, stqueue.ErrInvalidArg)
		}
		total += itemBytes
	}
	w := newBinWriterInto(dst, int(total))
	w.putQueueClientHeader(req.Header)
	w.putUint32(uint32(len(req.Items)))
	for i := range req.Items {
		w.putEnqueueReq(req.Items[i])
	}
	return w.buf, nil
}

// DecodeQueueEnqueueBatchReq decodes QueueEnqueueBatchReq from binary bytes.
func DecodeQueueEnqueueBatchReq(b []byte) (QueueEnqueueBatchReq, error) {
	return decodeQueueEnqueueBatchReq(b, false)
}

// decodeQueueEnqueueBatchReqBorrowed decodes QueueEnqueueBatchReq while
// borrowing ItemID, ConstraintKeys, Payload, and KeySample directly from b.
// Callers must not retain those slices after b is reused or released.
func decodeQueueEnqueueBatchReqBorrowed(b []byte) (QueueEnqueueBatchReq, error) {
	return decodeQueueEnqueueBatchReq(b, true)
}

func decodeQueueEnqueueBatchReq(b []byte, borrow bool) (QueueEnqueueBatchReq, error) {
	if len(b) > tcp.MaxBulkFrameBytes {
		return QueueEnqueueBatchReq{}, fmt.Errorf("%w: queue enqueue batch request size %d exceeds max bulk frame size %d: %w",
			ErrInvalidMessage, len(b), tcp.MaxBulkFrameBytes, tcp.ErrFrameTooLarge)
	}
	r := newBinReader(b)
	var req QueueEnqueueBatchReq
	var err error
	if req.Header, err = r.getQueueClientHeader(); err != nil {
		return req, err
	}
	n, err := r.getUint32()
	if err != nil {
		return req, err
	}
	if n == 0 || n > MaxEnqueueBatchItems {
		return req, fmt.Errorf("%w: queue enqueue batch item count %d must be in [1, %d]", ErrInvalidMessage, n, MaxEnqueueBatchItems)
	}
	if uint64(n) > uint64(r.remaining()/queueEnqueueReqMinWireSize) {
		return req, fmt.Errorf("%w: queue enqueue batch item count %d exceeds remaining %d", ErrInvalidMessage, n, r.remaining())
	}
	req.Items = make([]stqueue.EnqueueReq, int(n))
	for i := range req.Items {
		if req.Items[i], err = r.getEnqueueBatchItemWithBorrow(borrow); err != nil {
			return req, err
		}
	}
	if err := r.checkDone(); err != nil {
		return req, err
	}
	return req, nil
}

func wireErrWireSizeSafe(we WireError) (uint64, error) {
	if we.Code == WireErrNone {
		return 2, nil
	}
	msgLen := uint64(len(we.Msg))
	dataLen := uint64(len(we.Data))
	if msgLen > uint64(tcp.MaxBulkFrameBytes) || dataLen > uint64(tcp.MaxBulkFrameBytes) {
		return 0, fmt.Errorf("%w: wire error payload exceeds max bulk frame size %d: %w",
			ErrInvalidMessage, tcp.MaxBulkFrameBytes, tcp.ErrFrameTooLarge)
	}
	sz := uint64(2+4+4) + msgLen + dataLen
	if sz > uint64(tcp.MaxBulkFrameBytes) {
		return 0, fmt.Errorf("%w: wire error exceeds max bulk frame size %d: %w",
			ErrInvalidMessage, tcp.MaxBulkFrameBytes, tcp.ErrFrameTooLarge)
	}
	return sz, nil
}

func queueEnqueueBatchRespHint(resp *QueueEnqueueBatchResp) (int, error) {
	total, err := wireErrWireSizeSafe(resp.Err)
	if err != nil {
		return 0, err
	}
	if resp.Err.Code != WireErrNone {
		return int(total), nil
	}
	if len(resp.Results) > MaxEnqueueBatchItems {
		return 0, fmt.Errorf("%w: queue enqueue batch result count %d exceeds max %d: %w",
			ErrInvalidMessage, len(resp.Results), MaxEnqueueBatchItems, stqueue.ErrInvalidArg)
	}
	if total > uint64(tcp.MaxBulkFrameBytes)-4 {
		return 0, fmt.Errorf("%w: queue enqueue batch response exceeds max bulk frame size %d: %w",
			ErrInvalidMessage, tcp.MaxBulkFrameBytes, tcp.ErrFrameTooLarge)
	}
	total += 4
	for i := range resp.Results {
		it := &resp.Results[i]
		errSz, err := wireErrWireSizeSafe(it.Err)
		if err != nil {
			return 0, err
		}
		itemBytes := errSz
		switch it.Err.Code {
		case WireErrNone:
			itemBytes += 8 + queueItemKeyWireSize
		case WireErrQueueDuplicateItem:
			itemBytes += queueItemKeyWireSize + 16
		case WireErrQueueIdempotentDuplicate:
			itemBytes += queueItemKeyWireSize
		}
		if itemBytes > uint64(tcp.MaxBulkFrameBytes) || total > uint64(tcp.MaxBulkFrameBytes)-itemBytes {
			return 0, fmt.Errorf("%w: queue enqueue batch response exceeds max bulk frame size %d: %w",
				ErrInvalidMessage, tcp.MaxBulkFrameBytes, tcp.ErrFrameTooLarge)
		}
		total += itemBytes
	}
	return int(total), nil
}

// EncodeQueueEnqueueBatchResp encodes QueueEnqueueBatchResp to compact binary form.
func EncodeQueueEnqueueBatchResp(resp QueueEnqueueBatchResp) ([]byte, error) {
	return appendQueueEnqueueBatchResp(nil, resp)
}

func appendQueueEnqueueBatchResp(dst []byte, resp QueueEnqueueBatchResp) ([]byte, error) {
	hint, err := queueEnqueueBatchRespHint(&resp)
	if err != nil {
		return nil, err
	}
	return appendQueueEnqueueBatchRespWithHint(dst, resp, hint), nil
}

func appendQueueEnqueueBatchRespWithHint(dst []byte, resp QueueEnqueueBatchResp, hint int) []byte {
	w := newBinWriterInto(dst, hint)
	w.putWireError(resp.Err)
	if resp.Err.Code != WireErrNone {
		return w.buf
	}
	w.putUint32(uint32(len(resp.Results)))
	for i := range resp.Results {
		it := &resp.Results[i]
		w.putWireError(it.Err)
		switch it.Err.Code {
		case WireErrNone:
			w.putUint64(it.LSN)
			w.putItemKey(it.ItemIDHash)
		case WireErrQueueDuplicateItem:
			w.putItemKey(it.ItemIDHash)
			w.putBytes16(it.ExistingGroupID)
		case WireErrQueueIdempotentDuplicate:
			w.putItemKey(it.ItemIDHash)
		}
	}
	return w.buf
}

func encodeQueueEnqueueBatchRespMaybePooled(poolResp bool, resp QueueEnqueueBatchResp) ([]byte, *[]byte, error) {
	hint, err := queueEnqueueBatchRespHint(&resp)
	if err != nil {
		return nil, nil, err
	}
	if !poolResp {
		return appendQueueEnqueueBatchRespWithHint(nil, resp, hint), nil, nil
	}
	bp := acquireBinBuf(hint)
	b := appendQueueEnqueueBatchRespWithHint((*bp)[:0], resp, hint)
	*bp = b
	return b, bp, nil
}

// DecodeQueueEnqueueBatchResp decodes QueueEnqueueBatchResp from binary bytes.
func DecodeQueueEnqueueBatchResp(b []byte) (QueueEnqueueBatchResp, error) {
	if len(b) > tcp.MaxBulkFrameBytes {
		return QueueEnqueueBatchResp{}, fmt.Errorf("%w: queue enqueue batch response size %d exceeds max bulk frame size %d: %w",
			ErrInvalidMessage, len(b), tcp.MaxBulkFrameBytes, tcp.ErrFrameTooLarge)
	}
	r := newBinReader(b)
	var resp QueueEnqueueBatchResp
	var err error
	if resp.Err, err = r.getWireError(); err != nil {
		return resp, err
	}
	if resp.Err.Code == WireErrNone {
		n, err := r.getUint32()
		if err != nil {
			return resp, err
		}
		if n > MaxEnqueueBatchItems {
			return resp, fmt.Errorf("%w: queue enqueue batch result count %d exceeds max %d", ErrInvalidMessage, n, MaxEnqueueBatchItems)
		}
		if uint64(n) > uint64(r.remaining()/queueEnqueueBatchItemMinWireSize) {
			return resp, fmt.Errorf("%w: queue enqueue batch result count %d exceeds remaining %d", ErrInvalidMessage, n, r.remaining())
		}
		if n > 0 {
			resp.Results = make([]QueueEnqueueBatchItemResp, int(n))
			for i := range resp.Results {
				it := &resp.Results[i]
				if it.Err, err = r.getWireError(); err != nil {
					return resp, err
				}
				switch it.Err.Code {
				case WireErrNone:
					if it.LSN, err = r.getUint64(); err != nil {
						return resp, err
					}
					if it.ItemIDHash, err = r.getItemKey(); err != nil {
						return resp, err
					}
				case WireErrQueueDuplicateItem:
					if it.ItemIDHash, err = r.getItemKey(); err != nil {
						return resp, err
					}
					if it.ExistingGroupID, err = r.getBytes16(); err != nil {
						return resp, err
					}
				case WireErrQueueIdempotentDuplicate:
					if it.ItemIDHash, err = r.getItemKey(); err != nil {
						return resp, err
					}
				}
			}
		}
	}
	if err := r.checkDone(); err != nil {
		return resp, err
	}
	return resp, nil
}
