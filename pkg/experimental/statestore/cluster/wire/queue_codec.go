package wire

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
)

const (
	QueueClientHeaderSize            = 36 // ShardID(4) + Epoch(8) + TableVersion(8) + PartitionID(8) + OwnershipEpoch(8)
	queueScopePathWireSize           = 64 // 4*16
	QueuePointerKeyWireSize          = 84 // 4*16 (ScopePath) + BucketVer(4) + BucketID(8) + KeyHash(8)
	QueueItemKeyWireSize             = 16
	queueLogicalLeaseTokenWireSize   = stqueue.LogicalLeaseTokenWireSize
	QueueClaimedItemMinWireSize      = QueuePointerKeyWireSize + 4 + QueueItemKeyWireSize + 16 + 8 + 8 + 2 + 4 + 4 + 8 + queueLogicalLeaseTokenWireSize + 8 + 4 + 1 + 4 + 4 + 4 + 8 + 8
	queueAckLeaseMinWireSize         = QueueItemKeyWireSize + 8 + queueLogicalLeaseTokenWireSize + 4 + 8
	queueConfirmLeaseMinWireSize     = QueueItemKeyWireSize + 8 + queueLogicalLeaseTokenWireSize + 8 + 4
	queueConfirmBatchItemMinWireSize = 2 + 8     // WireErrNone(2) + LeaseExpiresAtMS(8); error case is >= 2+4+4=10
	queueAckBatchItemMinWireSize     = 2         // WireErrNone(2)
	queueEnqueueBatchItemMinWireSize = 2 + 4 + 4 // smallest WireError entry (code+empty msg+empty data); WireErrNone is 2+8+16=26
	QueueEnqueueReqMinWireSize       = QueuePointerKeyWireSize + 4 + 16 + 8 + 2 + 4 + 2 + 1 + 4 + 4 + 8 + 4 + 2 + 8 + 1 + 16 + 1 + 1
	queueEnqueueRespWireSize         = 8 + QueueItemKeyWireSize + 16
	queueColdLocHintWireSize         = 4 + 8 + 2 + 1 + 1
	QueueGroupJobSummaryWireSize     = QueueItemKeyWireSize + 16 + QueuePointerKeyWireSize + 8 + 8 + 1 + 1 + 1 + queueColdLocHintWireSize
	QueueTopKeyEntryMinWireSize      = 8 + 4 + 8 + 8
	queueStoredItemMinWireSize       = QueuePointerKeyWireSize + 4 + QueueItemKeyWireSize + 16 + 8 + 8 + 2 + 4 + 4 + 4 + 4 + 4 + 1 + 8 + queueLogicalLeaseTokenWireSize + 8 + 4 + 1 + 1
	QueuePointerSummaryWireSize      = QueuePointerKeyWireSize + 8*7 + 1 + 8 + 1 + 8 + 1 + 1
	QueueReadyEventWireSize          = 1 + QueuePointerKeyWireSize + 8*3 + 2 + 8 + 1 + 8
	QueueBucketRankingMinWireSize    = QueuePointerKeyWireSize + 8*5 + 1 + 8 + 8 + 8 + 4 + 8 + 8*3 + 1 + 4
	QueueAccountTrafficWireSize      = 16 + 8*8 + 8*5
	QueueEnvTrafficWireSize          = 32 + 8*8 + 8*5
	QueueFunctionTrafficWireSize     = queueScopePathWireSize + 8*8 + 8*5
	QueueHotKeyTrafficWireSize       = QueuePointerKeyWireSize + 8*8 + 8*5
	QueueClientTrafficMinWireSize    = 4 + 8*6 + 8*2
	QueueLittlesLawWireSize          = queueScopePathWireSize + 8*11 + 8*14
	queueLatencyTag                  = 1
	QueueLatencyHeaderWireSize       = 1 + 4 + 1 + 4
	queueHistogramWireSize           = 4*len(latency.Histogram{}.Bins) + 3*8
	QueueScopeLatencyWireSize        = queueScopePathWireSize + 1 + 4*queueHistogramWireSize + 8
	QueueClientDeathEntryMinWireSize = 4 + 8*5

	QueuePeekPointerRespHeaderBytes   = 2 + 1 + 4      // WireErrNone(2) + Truncated(1) + Count(4)
	QueueListPointersRespHeaderBytes  = 2 + 1 + 4      // WireErrNone(2) + Truncated(1) + Count(4)
	QueueReadyPointersRespHeaderBytes = 2 + 1 + 4      // WireErrNone(2) + Truncated(1) + Count(4)
	QueueItemsByGroupRespHeaderBytes  = 2 + 16 + 1 + 4 // WireErrNone(2) + GroupID(16) + Truncated(1) + Count(4)

	// bit flags packed into the trailing enqueue flags byte on the wire.
	// bit 0 preserves backwards compatibility with the previous TrackSingleton bool byte.
	QueueEnqueueFlagTrackSingleton  uint8 = 1 << 0
	QueueEnqueueFlagFinalizeOnEmpty uint8 = 1 << 1

	// optional trailing extension block tag for QueueClaimBatchResp.
	// emitted only when RetrySelection is true so default responses remain
	// bit-for-bit identical to legacy frames; older peers skip via checkDone().
	queueClaimBatchRespExtTag uint8 = 1
)

func (w *BinWriter) putQueueClientHeader(h ClientHeader) {
	w.PutUint32(h.ShardID)
	w.PutUint64(h.Epoch)
	w.PutUint64(h.TableVersion)
	w.PutUint64(uint64(h.PartitionID))
	w.PutUint64(uint64(h.OwnershipEpoch))
}

func (r *BinReader) getQueueClientHeader() (ClientHeader, error) {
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

func (w *BinWriter) putBytes16(b [16]byte) {
	w.Buf = append(w.Buf, b[:]...)
}

func (r *BinReader) getBytes16() ([16]byte, error) {
	var out [16]byte
	if r.Remaining() < 16 {
		return out, fmt.Errorf("%w: truncated 16-byte array", ErrInvalidMessage)
	}
	copy(out[:], r.B[r.Off:r.Off+16])
	r.Off += 16
	return out, nil
}

func (w *BinWriter) putPointerKey(p stqueue.PointerKey) {
	w.putBytes16(p.Scope.L1)
	w.putBytes16(p.Scope.L2)
	w.putBytes16(p.Scope.L3)
	w.putBytes16(p.Scope.L4)
	w.PutUint32(p.BucketVer)
	w.PutUint64(p.BucketID)
	w.PutUint64(p.KeyHash)
}

func (r *BinReader) getPointerKey() (stqueue.PointerKey, error) {
	var p stqueue.PointerKey
	if r.Remaining() < QueuePointerKeyWireSize {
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
	if p.BucketVer, err = r.GetUint32(); err != nil {
		return p, err
	}
	if p.BucketID, err = r.GetUint64(); err != nil {
		return p, err
	}
	if p.KeyHash, err = r.GetUint64(); err != nil {
		return p, err
	}
	return p, nil
}

func (w *BinWriter) putItemKey(k stqueue.ItemKey) {
	w.Buf = append(w.Buf, k[:]...)
}

func (r *BinReader) getItemKey() (stqueue.ItemKey, error) {
	var k stqueue.ItemKey
	if r.Remaining() < QueueItemKeyWireSize {
		return k, fmt.Errorf("%w: truncated item key", ErrInvalidMessage)
	}
	copy(k[:], r.B[r.Off:r.Off+QueueItemKeyWireSize])
	r.Off += QueueItemKeyWireSize
	return k, nil
}

func (w *BinWriter) putOptPointerKey(p *stqueue.PointerKey) {
	if p == nil {
		w.PutBool(false)
		return
	}
	w.PutBool(true)
	w.putPointerKey(*p)
}

func (r *BinReader) getOptPointerKey() (*stqueue.PointerKey, error) {
	has, err := r.GetBool()
	if err != nil || !has {
		return nil, err
	}
	p, err := r.getPointerKey()
	if err != nil {
		return nil, err
	}
	return &p, nil
}

func (w *BinWriter) putOptUint16(v *uint16) {
	if v == nil {
		w.PutBool(false)
		return
	}
	w.PutBool(true)
	w.PutUint16(*v)
}

func (r *BinReader) getOptUint16() (*uint16, error) {
	has, err := r.GetBool()
	if err != nil || !has {
		return nil, err
	}
	v, err := r.GetUint16()
	if err != nil {
		return nil, err
	}
	return &v, nil
}

func (w *BinWriter) putOptUint32(v *uint32) {
	if v == nil {
		w.PutBool(false)
		return
	}
	w.PutBool(true)
	w.PutUint32(*v)
}

func (r *BinReader) getOptUint32() (*uint32, error) {
	has, err := r.GetBool()
	if err != nil || !has {
		return nil, err
	}
	v, err := r.GetUint32()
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

func (w *BinWriter) putLogicalLeaseToken(tok stqueue.LogicalLeaseToken) {
	var raw [queueLogicalLeaseTokenWireSize]byte
	if tok != (stqueue.LogicalLeaseToken{}) {
		binary.BigEndian.PutUint32(raw[0:4], uint32(tok.PartitionID))
		binary.BigEndian.PutUint32(raw[4:8], uint32(tok.OwnershipEpoch))
		binary.BigEndian.PutUint64(raw[8:16], tok.Token)
	}
	w.Buf = append(w.Buf, raw[:]...)
}

func (r *BinReader) GetLogicalLeaseToken() (stqueue.LogicalLeaseToken, error) {
	if r.Remaining() < queueLogicalLeaseTokenWireSize {
		return stqueue.LogicalLeaseToken{}, fmt.Errorf("%w: truncated logical lease token", ErrInvalidMessage)
	}
	b := r.B[r.Off : r.Off+queueLogicalLeaseTokenWireSize]
	r.Off += queueLogicalLeaseTokenWireSize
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

func (w *BinWriter) putAckLeaseReq(a stqueue.AckLeaseReq) {
	w.putItemKey(a.ItemIDHash)
	w.PutUint64(a.LeaseToken)
	w.putLogicalLeaseToken(a.LogicalToken)
	w.PutString(a.ClientID)
	w.PutInt64(a.IdempotencyTTLMS)
}

func (r *BinReader) getAckLeaseReq() (stqueue.AckLeaseReq, error) {
	var a stqueue.AckLeaseReq
	var err error
	if a.ItemIDHash, err = r.getItemKey(); err != nil {
		return a, err
	}
	if a.LeaseToken, err = r.GetUint64(); err != nil {
		return a, err
	}
	if a.LogicalToken, err = r.GetLogicalLeaseToken(); err != nil {
		return a, err
	}
	if a.ClientID, err = r.GetString(); err != nil {
		return a, err
	}
	if a.IdempotencyTTLMS, err = r.GetInt64(); err != nil {
		return a, err
	}
	return a, nil
}

func (w *BinWriter) putClaimedItem(it stqueue.ClaimedItem) {
	w.putPointerKey(it.Pointer)
	w.PutBytes(it.ItemID)
	w.putItemKey(it.ItemIDHash)
	w.putBytes16(it.GroupID)
	w.PutInt64(it.AtMS)
	w.PutUint64(it.EnqueueLSN)
	w.PutUint16(it.Flags)
	w.PutBytes(it.ConstraintKeys)
	w.PutBytes(it.Payload)
	w.PutUint64(it.LeaseToken)
	w.putLogicalLeaseToken(it.LogicalToken)
	w.PutInt64(it.LeaseExpiresAtMS)
	w.PutString(it.ClientID)
	w.PutBool(it.Provisional)
	w.PutUint32(it.Attempt)
	w.PutUint32(it.ScavengeCount)
	w.PutUint32(it.ProvisionalExpiries)
	w.PutInt64(it.SystemLatencyMS)
	w.PutInt64(it.SojournLatencyMS)
}

func (r *BinReader) getClaimedItem() (stqueue.ClaimedItem, error) {
	var it stqueue.ClaimedItem
	var err error
	if it.Pointer, err = r.getPointerKey(); err != nil {
		return it, err
	}
	if it.ItemID, err = r.GetBytes(); err != nil {
		return it, err
	}
	if it.ItemIDHash, err = r.getItemKey(); err != nil {
		return it, err
	}
	if it.GroupID, err = r.getBytes16(); err != nil {
		return it, err
	}
	if it.AtMS, err = r.GetInt64(); err != nil {
		return it, err
	}
	if it.EnqueueLSN, err = r.GetUint64(); err != nil {
		return it, err
	}
	if it.Flags, err = r.GetUint16(); err != nil {
		return it, err
	}
	if it.ConstraintKeys, err = r.GetBytes(); err != nil {
		return it, err
	}
	if it.Payload, err = r.GetBytes(); err != nil {
		return it, err
	}
	if it.LeaseToken, err = r.GetUint64(); err != nil {
		return it, err
	}
	if it.LogicalToken, err = r.GetLogicalLeaseToken(); err != nil {
		return it, err
	}
	if it.LeaseExpiresAtMS, err = r.GetInt64(); err != nil {
		return it, err
	}
	if it.ClientID, err = r.GetString(); err != nil {
		return it, err
	}
	if it.Provisional, err = r.GetBool(); err != nil {
		return it, err
	}
	if it.Attempt, err = r.GetUint32(); err != nil {
		return it, err
	}
	if it.ScavengeCount, err = r.GetUint32(); err != nil {
		return it, err
	}
	if it.ProvisionalExpiries, err = r.GetUint32(); err != nil {
		return it, err
	}
	if it.SystemLatencyMS, err = r.GetInt64(); err != nil {
		return it, err
	}
	if it.SojournLatencyMS, err = r.GetInt64(); err != nil {
		return it, err
	}
	return it, nil
}

// --- QueueEnqueue ---

// EncodeQueueEnqueueReq encodes QueueEnqueueReq to compact binary form.
func EncodeQueueEnqueueReq(req QueueEnqueueReq) ([]byte, error) {
	return AppendQueueEnqueueReq(nil, req)
}

func AppendQueueEnqueueReq(dst []byte, req QueueEnqueueReq) ([]byte, error) {
	if err := validateEnqueueReqFields(&req.Req); err != nil {
		return nil, err
	}
	hint := QueueClientHeaderSize + EnqueueReqWireSize(&req.Req)
	w := newBinWriterInto(dst, hint)
	w.putQueueClientHeader(req.Header)
	w.putEnqueueReq(req.Req)
	return w.Buf, nil
}

// DecodeQueueEnqueueReq decodes QueueEnqueueReq from binary bytes.
func DecodeQueueEnqueueReq(b []byte) (QueueEnqueueReq, error) {
	return decodeQueueEnqueueReq(b, false)
}

// decodeQueueEnqueueReqBorrowed decodes QueueEnqueueReq while borrowing ItemID,
// ConstraintKeys, Payload, and KeySample directly from b. Callers must not
// retain those slices after b is reused or released.
func DecodeQueueEnqueueReqBorrowed(b []byte) (QueueEnqueueReq, error) {
	return decodeQueueEnqueueReq(b, true)
}

func decodeQueueEnqueueReq(b []byte, borrow bool) (QueueEnqueueReq, error) {
	r := NewBinReader(b)
	var req QueueEnqueueReq
	var err error
	if req.Header, err = r.getQueueClientHeader(); err != nil {
		return req, err
	}
	if req.Req, err = r.getEnqueueReqWithBorrow(borrow); err != nil {
		return req, err
	}
	if err := r.CheckDone(); err != nil {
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
	hint := WireErrHint(resp.Err)
	switch resp.Err.Code {
	case WireErrNone:
		hint += 8 + QueueItemKeyWireSize
	case WireErrQueueDuplicateItem:
		hint += QueueItemKeyWireSize + 16
	case WireErrQueueIdempotentDuplicate:
		hint += QueueItemKeyWireSize
	}
	return hint
}

func appendQueueEnqueueResp(dst []byte, resp QueueEnqueueResp) ([]byte, error) {
	w := newBinWriterInto(dst, queueEnqueueRespHint(&resp))
	w.PutWireError(resp.Err)
	switch resp.Err.Code {
	case WireErrNone:
		w.PutUint64(resp.LSN)
		w.putItemKey(resp.ItemIDHash)
	case WireErrQueueDuplicateItem:
		w.putItemKey(resp.ItemIDHash)
		w.putBytes16(resp.ExistingGroupID)
	case WireErrQueueIdempotentDuplicate:
		w.putItemKey(resp.ItemIDHash)
	}
	return w.Buf, nil
}

func EncodeQueueEnqueueRespMaybePooled(poolResp bool, resp QueueEnqueueResp) ([]byte, *[]byte, error) {
	if !poolResp {
		b, err := appendQueueEnqueueResp(nil, resp)
		return b, nil, err
	}
	bp := AcquireBinBuf(queueEnqueueRespHint(&resp))
	b, err := appendQueueEnqueueResp((*bp)[:0], resp)
	if err != nil {
		ReleaseBinBuf(bp)
		return nil, nil, err
	}
	*bp = b
	return b, bp, nil
}

// DecodeQueueEnqueueResp decodes QueueEnqueueResp from binary bytes.
func DecodeQueueEnqueueResp(b []byte) (QueueEnqueueResp, error) {
	r := NewBinReader(b)
	var resp QueueEnqueueResp
	var err error
	if resp.Err, err = r.GetWireError(); err != nil {
		return resp, err
	}
	switch resp.Err.Code {
	case WireErrNone:
		if resp.LSN, err = r.GetUint64(); err != nil {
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
	if err := r.CheckDone(); err != nil {
		return resp, err
	}
	return resp, nil
}

// --- QueueClaimBatch ---

// EncodeQueueClaimBatchReq encodes QueueClaimBatchReq to compact binary form.
func EncodeQueueClaimBatchReq(req QueueClaimBatchReq) ([]byte, error) {
	return AppendQueueClaimBatchReq(nil, req)
}

func AppendQueueClaimBatchReq(dst []byte, req QueueClaimBatchReq) ([]byte, error) {
	if uint64(len(req.Req.ClientID)) > math.MaxUint32 {
		return nil, fmt.Errorf("%w: queue claim batch ClientID exceeds uint32", ErrInvalidMessage)
	}
	hint := QueueClientHeaderSize + QueuePointerKeyWireSize + 8 + 8 + 8 + 1 + 1 + 16 + 4 + len(req.Req.ClientID)
	w := newBinWriterInto(dst, hint)
	w.putQueueClientHeader(req.Header)
	w.putPointerKey(req.Req.Pointer)
	w.PutInt64(int64(req.Req.MaxItems))
	w.PutInt64(req.Req.LookaheadMS)
	w.PutInt64(req.Req.LeaseTTLMS)
	w.PutBool(req.Req.Provisional)
	w.PutBool(req.Req.Sequential)
	w.putBytes16(req.Req.OwnerID)
	w.PutString(req.Req.ClientID)
	return w.Buf, nil
}

// DecodeQueueClaimBatchReq decodes QueueClaimBatchReq from binary bytes.
func DecodeQueueClaimBatchReq(b []byte) (QueueClaimBatchReq, error) {
	r := NewBinReader(b)
	var req QueueClaimBatchReq
	var err error
	if req.Header, err = r.getQueueClientHeader(); err != nil {
		return req, err
	}
	if req.Req.Pointer, err = r.getPointerKey(); err != nil {
		return req, err
	}
	maxItems, err := r.GetInt64()
	if err != nil {
		return req, err
	}
	req.Req.MaxItems = int(maxItems)
	if req.Req.LookaheadMS, err = r.GetInt64(); err != nil {
		return req, err
	}
	if req.Req.LeaseTTLMS, err = r.GetInt64(); err != nil {
		return req, err
	}
	if req.Req.Provisional, err = r.GetBool(); err != nil {
		return req, err
	}
	if req.Req.Sequential, err = r.GetBool(); err != nil {
		return req, err
	}
	if req.Req.OwnerID, err = r.getBytes16(); err != nil {
		return req, err
	}
	if req.Req.ClientID, err = r.GetString(); err != nil {
		return req, err
	}
	if err := r.CheckDone(); err != nil {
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
		return WireErrHint(resp.Err), nil
	}
	if uint64(len(resp.Resp.Items)) > math.MaxUint32 {
		return 0, fmt.Errorf("%w: queue claimed item count %d exceeds uint32", ErrInvalidMessage, len(resp.Resp.Items))
	}
	hint := WireErrHint(resp.Err) + 8 + 8 + 1 + 8 + 4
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
		hint += QueueClaimedItemMinWireSize + len(it.ItemID) + len(it.ConstraintKeys) + len(it.Payload) + len(it.ClientID)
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
	w.PutWireError(resp.Err)
	if resp.Err.Code != WireErrNone {
		return w.Buf
	}
	w.PutInt64(resp.Resp.RemainingCount)
	w.PutInt64(resp.Resp.NextAtMS)
	w.PutBool(resp.Resp.Parked)
	w.PutInt64(resp.Resp.WakeAtMS)
	w.PutUint32(uint32(len(resp.Resp.Items)))
	for i := range resp.Resp.Items {
		w.putClaimedItem(resp.Resp.Items[i])
	}
	if resp.Resp.RetrySelection {
		w.PutUint8(queueClaimBatchRespExtTag)
		w.PutExtension(func(ew *BinWriter) {
			ew.PutBool(resp.Resp.RetrySelection)
		})
	}
	return w.Buf
}

func EncodeQueueClaimBatchRespMaybePooled(poolResp bool, resp QueueClaimBatchResp) ([]byte, *[]byte, error) {
	hint, err := queueClaimBatchRespHint(&resp)
	if err != nil {
		return nil, nil, err
	}
	if !poolResp {
		return appendQueueClaimBatchRespWithHint(nil, resp, hint), nil, nil
	}
	bp := AcquireBinBuf(hint)
	b := appendQueueClaimBatchRespWithHint((*bp)[:0], resp, hint)
	*bp = b
	return b, bp, nil
}

// DecodeQueueClaimBatchResp decodes QueueClaimBatchResp from binary bytes.
func DecodeQueueClaimBatchResp(b []byte) (QueueClaimBatchResp, error) {
	r := NewBinReader(b)
	var resp QueueClaimBatchResp
	var err error
	if resp.Err, err = r.GetWireError(); err != nil {
		return resp, err
	}
	if resp.Err.Code == WireErrNone {
		if resp.Resp.RemainingCount, err = r.GetInt64(); err != nil {
			return resp, err
		}
		if resp.Resp.NextAtMS, err = r.GetInt64(); err != nil {
			return resp, err
		}
		if resp.Resp.Parked, err = r.GetBool(); err != nil {
			return resp, err
		}
		if resp.Resp.WakeAtMS, err = r.GetInt64(); err != nil {
			return resp, err
		}
		n, err := r.GetUint32()
		if err != nil {
			return resp, err
		}
		if uint64(n) > uint64(r.Remaining()/QueueClaimedItemMinWireSize) || n > math.MaxInt32 {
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
		if r.Remaining() > 0 && r.B[r.Off] == queueClaimBatchRespExtTag {
			r.Off++
			if r.Remaining() == 0 {
				return resp, fmt.Errorf("%w: truncated queue claim batch extension", ErrInvalidMessage)
			}
			ext, ok, err := r.ReadExtension()
			if err != nil {
				return resp, err
			}
			if ok {
				if resp.Resp.RetrySelection, err = ext.GetBool(); err != nil {
					return resp, err
				}
				if err := ext.CheckDone(); err != nil {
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

// --- QueueClaimWork ---

// EncodeQueueClaimWorkReq encodes QueueClaimWorkReq to compact binary form,
// storing Req.MaxWait as MaxWaitMS (int64 milliseconds).
func EncodeQueueClaimWorkReq(req QueueClaimWorkReq) ([]byte, error) {
	return AppendQueueClaimWorkReq(nil, req)
}

func AppendQueueClaimWorkReq(dst []byte, req QueueClaimWorkReq) ([]byte, error) {
	if uint64(len(req.Req.ClientID)) > math.MaxUint32 {
		return nil, fmt.Errorf("%w: queue claim work ClientID exceeds uint32", ErrInvalidMessage)
	}
	hint := QueueClientHeaderSize + 16 + 8 + 4 + len(req.Req.ClientID) + 8 + 8 + 1 + 8 + 8 + 4
	w := newBinWriterInto(dst, hint)
	w.putQueueClientHeader(req.Header)
	w.putBytes16(req.Req.OwnerID)
	w.PutUint64(req.Req.Seq)
	w.PutString(req.Req.ClientID)
	w.PutInt64(int64(req.Req.MaxItems))
	w.PutInt64(req.Req.LeaseTTLMS)
	w.PutBool(req.Req.Provisional)
	w.PutInt64(req.Req.LookaheadMS)
	w.PutInt64(req.Req.MaxWait.Milliseconds())
	w.PutUint32(req.Req.ShardID)
	return w.Buf, nil
}

// DecodeQueueClaimWorkReq decodes QueueClaimWorkReq from binary bytes.
func DecodeQueueClaimWorkReq(b []byte) (QueueClaimWorkReq, error) {
	r := NewBinReader(b)
	var req QueueClaimWorkReq
	var err error
	if req.Header, err = r.getQueueClientHeader(); err != nil {
		return req, err
	}
	if req.Req.OwnerID, err = r.getBytes16(); err != nil {
		return req, err
	}
	if req.Req.Seq, err = r.GetUint64(); err != nil {
		return req, err
	}
	if req.Req.ClientID, err = r.GetString(); err != nil {
		return req, err
	}
	maxItems, err := r.GetInt64()
	if err != nil {
		return req, err
	}
	req.Req.MaxItems = int(maxItems)
	if req.Req.LeaseTTLMS, err = r.GetInt64(); err != nil {
		return req, err
	}
	if req.Req.Provisional, err = r.GetBool(); err != nil {
		return req, err
	}
	if req.Req.LookaheadMS, err = r.GetInt64(); err != nil {
		return req, err
	}
	maxWaitMS, err := r.GetInt64()
	if err != nil {
		return req, err
	}
	const maxDurationMS = math.MaxInt64 / int64(time.Millisecond)
	if maxWaitMS > maxDurationMS || maxWaitMS < -maxDurationMS {
		return req, fmt.Errorf("%w: queue claim work MaxWaitMS %d overflows duration", ErrInvalidMessage, maxWaitMS)
	}
	req.Req.MaxWait = time.Duration(maxWaitMS) * time.Millisecond
	if req.Req.ShardID, err = r.GetUint32(); err != nil {
		return req, err
	}
	if err := r.CheckDone(); err != nil {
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
		return WireErrHint(resp.Err), nil
	}
	if uint64(len(resp.Resp.Items)) > math.MaxUint32 {
		return 0, fmt.Errorf("%w: queue claim work item count %d exceeds uint32", ErrInvalidMessage, len(resp.Resp.Items))
	}
	hint := WireErrHint(resp.Err) + QueuePointerKeyWireSize + 8 + 8 + 2 + 4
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
		hint += QueueClaimedItemMinWireSize + len(it.ItemID) + len(it.ConstraintKeys) + len(it.Payload) + len(it.ClientID)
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
	w.PutWireError(resp.Err)
	if resp.Err.Code != WireErrNone {
		return w.Buf
	}
	w.putPointerKey(resp.Resp.Pointer)
	w.PutInt64(resp.Resp.RemainingCount)
	w.PutInt64(resp.Resp.NextAtMS)
	w.PutUint16(resp.Resp.Priority)
	w.PutUint32(uint32(len(resp.Resp.Items)))
	for i := range resp.Resp.Items {
		w.putClaimedItem(resp.Resp.Items[i])
	}
	return w.Buf
}

func EncodeQueueClaimWorkRespMaybePooled(poolResp bool, resp QueueClaimWorkResp) ([]byte, *[]byte, error) {
	hint, err := queueClaimWorkRespHint(&resp)
	if err != nil {
		return nil, nil, err
	}
	if !poolResp {
		return appendQueueClaimWorkRespWithHint(nil, resp, hint), nil, nil
	}
	bp := AcquireBinBuf(hint)
	b := appendQueueClaimWorkRespWithHint((*bp)[:0], resp, hint)
	*bp = b
	return b, bp, nil
}

// DecodeQueueClaimWorkResp decodes QueueClaimWorkResp from binary bytes.
func DecodeQueueClaimWorkResp(b []byte) (QueueClaimWorkResp, error) {
	r := NewBinReader(b)
	var resp QueueClaimWorkResp
	var err error
	if resp.Err, err = r.GetWireError(); err != nil {
		return resp, err
	}
	if resp.Err.Code == WireErrNone {
		if resp.Resp.Pointer, err = r.getPointerKey(); err != nil {
			return resp, err
		}
		if resp.Resp.RemainingCount, err = r.GetInt64(); err != nil {
			return resp, err
		}
		if resp.Resp.NextAtMS, err = r.GetInt64(); err != nil {
			return resp, err
		}
		if resp.Resp.Priority, err = r.GetUint16(); err != nil {
			return resp, err
		}
		n, err := r.GetUint32()
		if err != nil {
			return resp, err
		}
		if uint64(n) > uint64(r.Remaining()/QueueClaimedItemMinWireSize) || n > math.MaxInt32 {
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
	if err := r.CheckDone(); err != nil {
		return resp, err
	}
	return resp, nil
}

// --- QueueConfirmLease ---

// EncodeQueueConfirmLeaseReq encodes QueueConfirmLeaseReq to compact binary form.
func EncodeQueueConfirmLeaseReq(req QueueConfirmLeaseReq) ([]byte, error) {
	return AppendQueueConfirmLeaseReq(nil, req)
}

func AppendQueueConfirmLeaseReq(dst []byte, req QueueConfirmLeaseReq) ([]byte, error) {
	if uint64(len(req.Req.ClientID)) > math.MaxUint32 {
		return nil, fmt.Errorf("%w: queue confirm lease ClientID exceeds uint32", ErrInvalidMessage)
	}
	if err := validateLogicalLeaseTokenWire(req.Req.LogicalToken); err != nil {
		return nil, err
	}
	hint := QueueClientHeaderSize + queueConfirmLeaseMinWireSize + len(req.Req.ClientID)
	w := newBinWriterInto(dst, hint)
	w.putQueueClientHeader(req.Header)
	w.putItemKey(req.Req.ItemIDHash)
	w.PutUint64(req.Req.LeaseToken)
	w.putLogicalLeaseToken(req.Req.LogicalToken)
	w.PutInt64(req.Req.LeaseTTLMS)
	w.PutString(req.Req.ClientID)
	return w.Buf, nil
}

// DecodeQueueConfirmLeaseReq decodes QueueConfirmLeaseReq from binary bytes.
func DecodeQueueConfirmLeaseReq(b []byte) (QueueConfirmLeaseReq, error) {
	r := NewBinReader(b)
	var req QueueConfirmLeaseReq
	var err error
	if req.Header, err = r.getQueueClientHeader(); err != nil {
		return req, err
	}
	if req.Req.ItemIDHash, err = r.getItemKey(); err != nil {
		return req, err
	}
	if req.Req.LeaseToken, err = r.GetUint64(); err != nil {
		return req, err
	}
	if req.Req.LogicalToken, err = r.GetLogicalLeaseToken(); err != nil {
		return req, err
	}
	if req.Req.LeaseTTLMS, err = r.GetInt64(); err != nil {
		return req, err
	}
	if req.Req.ClientID, err = r.GetString(); err != nil {
		return req, err
	}
	if err := r.CheckDone(); err != nil {
		return req, err
	}
	return req, nil
}

// EncodeQueueConfirmLeaseResp encodes QueueConfirmLeaseResp to compact binary form.
func EncodeQueueConfirmLeaseResp(resp QueueConfirmLeaseResp) ([]byte, error) {
	return appendQueueConfirmLeaseResp(nil, resp)
}

func queueConfirmLeaseRespHint(resp *QueueConfirmLeaseResp) int {
	hint := WireErrHint(resp.Err)
	if resp.Err.Code == WireErrNone {
		hint += 8
	}
	return hint
}

func appendQueueConfirmLeaseResp(dst []byte, resp QueueConfirmLeaseResp) ([]byte, error) {
	w := newBinWriterInto(dst, queueConfirmLeaseRespHint(&resp))
	w.PutWireError(resp.Err)
	if resp.Err.Code == WireErrNone {
		w.PutInt64(resp.LeaseExpiresAtMS)
	}
	return w.Buf, nil
}

func EncodeQueueConfirmLeaseRespMaybePooled(poolResp bool, resp QueueConfirmLeaseResp) ([]byte, *[]byte, error) {
	if !poolResp {
		b, err := appendQueueConfirmLeaseResp(nil, resp)
		return b, nil, err
	}
	bp := AcquireBinBuf(queueConfirmLeaseRespHint(&resp))
	b, err := appendQueueConfirmLeaseResp((*bp)[:0], resp)
	if err != nil {
		ReleaseBinBuf(bp)
		return nil, nil, err
	}
	*bp = b
	return b, bp, nil
}

// DecodeQueueConfirmLeaseResp decodes QueueConfirmLeaseResp from binary bytes.
func DecodeQueueConfirmLeaseResp(b []byte) (QueueConfirmLeaseResp, error) {
	r := NewBinReader(b)
	var resp QueueConfirmLeaseResp
	var err error
	if resp.Err, err = r.GetWireError(); err != nil {
		return resp, err
	}
	if resp.Err.Code == WireErrNone {
		if resp.LeaseExpiresAtMS, err = r.GetInt64(); err != nil {
			return resp, err
		}
	}
	if err := r.CheckDone(); err != nil {
		return resp, err
	}
	return resp, nil
}

// --- QueueExtendLease ---

// EncodeQueueExtendLeaseReq encodes QueueExtendLeaseReq to compact binary form.
func EncodeQueueExtendLeaseReq(req QueueExtendLeaseReq) ([]byte, error) {
	return AppendQueueExtendLeaseReq(nil, req)
}

func AppendQueueExtendLeaseReq(dst []byte, req QueueExtendLeaseReq) ([]byte, error) {
	if uint64(len(req.Req.ClientID)) > math.MaxUint32 {
		return nil, fmt.Errorf("%w: queue extend lease ClientID exceeds uint32", ErrInvalidMessage)
	}
	if err := validateLogicalLeaseTokenWire(req.Req.LogicalToken); err != nil {
		return nil, err
	}
	hint := QueueClientHeaderSize + QueueItemKeyWireSize + 8 + queueLogicalLeaseTokenWireSize + 8 + 1 + 4 + len(req.Req.ClientID)
	w := newBinWriterInto(dst, hint)
	w.putQueueClientHeader(req.Header)
	w.putItemKey(req.Req.ItemIDHash)
	w.PutUint64(req.Req.LeaseToken)
	w.putLogicalLeaseToken(req.Req.LogicalToken)
	w.PutInt64(req.Req.NewLeaseTTLMS)
	w.PutBool(req.Req.Confirm)
	w.PutString(req.Req.ClientID)
	return w.Buf, nil
}

// DecodeQueueExtendLeaseReq decodes QueueExtendLeaseReq from binary bytes.
func DecodeQueueExtendLeaseReq(b []byte) (QueueExtendLeaseReq, error) {
	r := NewBinReader(b)
	var req QueueExtendLeaseReq
	var err error
	if req.Header, err = r.getQueueClientHeader(); err != nil {
		return req, err
	}
	if req.Req.ItemIDHash, err = r.getItemKey(); err != nil {
		return req, err
	}
	if req.Req.LeaseToken, err = r.GetUint64(); err != nil {
		return req, err
	}
	if req.Req.LogicalToken, err = r.GetLogicalLeaseToken(); err != nil {
		return req, err
	}
	if req.Req.NewLeaseTTLMS, err = r.GetInt64(); err != nil {
		return req, err
	}
	if req.Req.Confirm, err = r.GetBool(); err != nil {
		return req, err
	}
	if req.Req.ClientID, err = r.GetString(); err != nil {
		return req, err
	}
	if err := r.CheckDone(); err != nil {
		return req, err
	}
	return req, nil
}

// EncodeQueueExtendLeaseResp encodes QueueExtendLeaseResp to compact binary form.
func EncodeQueueExtendLeaseResp(resp QueueExtendLeaseResp) ([]byte, error) {
	return appendQueueExtendLeaseResp(nil, resp)
}

func queueExtendLeaseRespHint(resp *QueueExtendLeaseResp) int {
	hint := WireErrHint(resp.Err)
	if resp.Err.Code == WireErrNone {
		hint += 8
	}
	return hint
}

func appendQueueExtendLeaseResp(dst []byte, resp QueueExtendLeaseResp) ([]byte, error) {
	w := newBinWriterInto(dst, queueExtendLeaseRespHint(&resp))
	w.PutWireError(resp.Err)
	if resp.Err.Code == WireErrNone {
		w.PutInt64(resp.LeaseExpiresAtMS)
	}
	return w.Buf, nil
}

func EncodeQueueExtendLeaseRespMaybePooled(poolResp bool, resp QueueExtendLeaseResp) ([]byte, *[]byte, error) {
	if !poolResp {
		b, err := appendQueueExtendLeaseResp(nil, resp)
		return b, nil, err
	}
	bp := AcquireBinBuf(queueExtendLeaseRespHint(&resp))
	b, err := appendQueueExtendLeaseResp((*bp)[:0], resp)
	if err != nil {
		ReleaseBinBuf(bp)
		return nil, nil, err
	}
	*bp = b
	return b, bp, nil
}

// DecodeQueueExtendLeaseResp decodes QueueExtendLeaseResp from binary bytes.
func DecodeQueueExtendLeaseResp(b []byte) (QueueExtendLeaseResp, error) {
	r := NewBinReader(b)
	var resp QueueExtendLeaseResp
	var err error
	if resp.Err, err = r.GetWireError(); err != nil {
		return resp, err
	}
	if resp.Err.Code == WireErrNone {
		if resp.LeaseExpiresAtMS, err = r.GetInt64(); err != nil {
			return resp, err
		}
	}
	if err := r.CheckDone(); err != nil {
		return resp, err
	}
	return resp, nil
}

// --- QueueAckLease ---

// EncodeQueueAckLeaseReq encodes QueueAckLeaseReq to compact binary form.
func EncodeQueueAckLeaseReq(req QueueAckLeaseReq) ([]byte, error) {
	return AppendQueueAckLeaseReq(nil, req)
}

func AppendQueueAckLeaseReq(dst []byte, req QueueAckLeaseReq) ([]byte, error) {
	if uint64(len(req.Req.ClientID)) > math.MaxUint32 {
		return nil, fmt.Errorf("%w: queue ack lease ClientID exceeds uint32", ErrInvalidMessage)
	}
	if err := validateLogicalLeaseTokenWire(req.Req.LogicalToken); err != nil {
		return nil, err
	}
	hint := QueueClientHeaderSize + queueAckLeaseMinWireSize + len(req.Req.ClientID)
	w := newBinWriterInto(dst, hint)
	w.putQueueClientHeader(req.Header)
	w.putAckLeaseReq(req.Req)
	return w.Buf, nil
}

// DecodeQueueAckLeaseReq decodes QueueAckLeaseReq from binary bytes.
func DecodeQueueAckLeaseReq(b []byte) (QueueAckLeaseReq, error) {
	r := NewBinReader(b)
	var req QueueAckLeaseReq
	var err error
	if req.Header, err = r.getQueueClientHeader(); err != nil {
		return req, err
	}
	if req.Req, err = r.getAckLeaseReq(); err != nil {
		return req, err
	}
	if err := r.CheckDone(); err != nil {
		return req, err
	}
	return req, nil
}

// EncodeQueueAckLeaseResp encodes QueueAckLeaseResp to compact binary form.
func EncodeQueueAckLeaseResp(resp QueueAckLeaseResp) ([]byte, error) {
	return appendQueueAckLeaseResp(nil, resp)
}

func appendQueueAckLeaseResp(dst []byte, resp QueueAckLeaseResp) ([]byte, error) {
	w := newBinWriterInto(dst, WireErrHint(resp.Err))
	w.PutWireError(resp.Err)
	return w.Buf, nil
}

func EncodeQueueAckLeaseRespMaybePooled(poolResp bool, resp QueueAckLeaseResp) ([]byte, *[]byte, error) {
	if !poolResp {
		b, err := appendQueueAckLeaseResp(nil, resp)
		return b, nil, err
	}
	bp := AcquireBinBuf(WireErrHint(resp.Err))
	b, err := appendQueueAckLeaseResp((*bp)[:0], resp)
	if err != nil {
		ReleaseBinBuf(bp)
		return nil, nil, err
	}
	*bp = b
	return b, bp, nil
}

// DecodeQueueAckLeaseResp decodes QueueAckLeaseResp from binary bytes.
func DecodeQueueAckLeaseResp(b []byte) (QueueAckLeaseResp, error) {
	r := NewBinReader(b)
	var resp QueueAckLeaseResp
	var err error
	if resp.Err, err = r.GetWireError(); err != nil {
		return resp, err
	}
	if err := r.CheckDone(); err != nil {
		return resp, err
	}
	return resp, nil
}

// --- QueueRequeue ---

// EncodeQueueRequeueReq encodes QueueRequeueReq to compact binary form.
func EncodeQueueRequeueReq(req QueueRequeueReq) ([]byte, error) {
	return AppendQueueRequeueReq(nil, req)
}

func AppendQueueRequeueReq(dst []byte, req QueueRequeueReq) ([]byte, error) {
	if uint64(len(req.Req.Payload)) > math.MaxUint32 || uint64(len(req.Req.ClientID)) > math.MaxUint32 {
		return nil, fmt.Errorf("%w: queue requeue field exceeds uint32", ErrInvalidMessage)
	}
	if err := validateLogicalLeaseTokenWire(req.Req.LogicalToken); err != nil {
		return nil, err
	}
	hint := QueueClientHeaderSize + QueueItemKeyWireSize + 8 + queueLogicalLeaseTokenWireSize + 8 + 1 + 1 + 1 + 1 + 4 + len(req.Req.Payload) + 4 + len(req.Req.ClientID)
	if req.Req.NewPointer != nil {
		hint += QueuePointerKeyWireSize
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
	w.PutUint64(req.Req.LeaseToken)
	w.putLogicalLeaseToken(req.Req.LogicalToken)
	w.PutInt64(req.Req.NewAtMS)
	w.putOptPointerKey(req.Req.NewPointer)
	w.putOptUint16(req.Req.Flags)
	w.putOptUint32(req.Req.Attempt)
	w.PutBool(req.Req.ReplacePayload)
	w.PutBytes(req.Req.Payload)
	w.PutString(req.Req.ClientID)
	return w.Buf, nil
}

// DecodeQueueRequeueReq decodes QueueRequeueReq from binary bytes.
func DecodeQueueRequeueReq(b []byte) (QueueRequeueReq, error) {
	return decodeQueueRequeueReq(b, false)
}

// decodeQueueRequeueReqBorrowed decodes QueueRequeueReq while borrowing
// req.Req.Payload directly from b. Callers must not retain Payload after b is
// reused or released.
func DecodeQueueRequeueReqBorrowed(b []byte) (QueueRequeueReq, error) {
	return decodeQueueRequeueReq(b, true)
}

func decodeQueueRequeueReq(b []byte, borrow bool) (QueueRequeueReq, error) {
	r := NewBinReader(b)
	var req QueueRequeueReq
	var err error
	if req.Header, err = r.getQueueClientHeader(); err != nil {
		return req, err
	}
	if req.Req.ItemIDHash, err = r.getItemKey(); err != nil {
		return req, err
	}
	if req.Req.LeaseToken, err = r.GetUint64(); err != nil {
		return req, err
	}
	if req.Req.LogicalToken, err = r.GetLogicalLeaseToken(); err != nil {
		return req, err
	}
	if req.Req.NewAtMS, err = r.GetInt64(); err != nil {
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
	if req.Req.ReplacePayload, err = r.GetBool(); err != nil {
		return req, err
	}
	if borrow {
		if req.Req.Payload, err = r.getBytesBorrowed(); err != nil {
			return req, err
		}
	} else {
		if req.Req.Payload, err = r.GetBytes(); err != nil {
			return req, err
		}
	}
	if req.Req.ClientID, err = r.GetString(); err != nil {
		return req, err
	}
	if err := r.CheckDone(); err != nil {
		return req, err
	}
	return req, nil
}

// EncodeQueueRequeueResp encodes QueueRequeueResp to compact binary form.
func EncodeQueueRequeueResp(resp QueueRequeueResp) ([]byte, error) {
	return appendQueueRequeueResp(nil, resp)
}

func appendQueueRequeueResp(dst []byte, resp QueueRequeueResp) ([]byte, error) {
	w := newBinWriterInto(dst, WireErrHint(resp.Err))
	w.PutWireError(resp.Err)
	return w.Buf, nil
}

func EncodeQueueRequeueRespMaybePooled(poolResp bool, resp QueueRequeueResp) ([]byte, *[]byte, error) {
	if !poolResp {
		b, err := appendQueueRequeueResp(nil, resp)
		return b, nil, err
	}
	bp := AcquireBinBuf(WireErrHint(resp.Err))
	b, err := appendQueueRequeueResp((*bp)[:0], resp)
	if err != nil {
		ReleaseBinBuf(bp)
		return nil, nil, err
	}
	*bp = b
	return b, bp, nil
}

// DecodeQueueRequeueResp decodes QueueRequeueResp from binary bytes.
func DecodeQueueRequeueResp(b []byte) (QueueRequeueResp, error) {
	r := NewBinReader(b)
	var resp QueueRequeueResp
	var err error
	if resp.Err, err = r.GetWireError(); err != nil {
		return resp, err
	}
	if err := r.CheckDone(); err != nil {
		return resp, err
	}
	return resp, nil
}

// --- QueueUnclaimAndPark ---

// EncodeQueueUnclaimAndParkReq encodes QueueUnclaimAndParkReq to compact binary form.
func EncodeQueueUnclaimAndParkReq(req QueueUnclaimAndParkReq) ([]byte, error) {
	return AppendQueueUnclaimAndParkReq(nil, req)
}

func AppendQueueUnclaimAndParkReq(dst []byte, req QueueUnclaimAndParkReq) ([]byte, error) {
	if uint64(len(req.Req.Items)) > math.MaxUint32 || uint64(len(req.Req.ClientID)) > math.MaxUint32 {
		return nil, fmt.Errorf("%w: queue unclaim and park field exceeds uint32", ErrInvalidMessage)
	}
	hint := QueueClientHeaderSize + QueuePointerKeyWireSize + 4 + 8 + 8 + 8 + 4 + len(req.Req.ClientID)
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
	w.PutUint32(uint32(len(req.Req.Items)))
	for i := range req.Req.Items {
		w.putAckLeaseReq(req.Req.Items[i])
	}
	w.PutInt64(req.Req.ParkWakeAtMS)
	w.PutInt64(req.Req.ParkTTLMS)
	w.PutInt64(req.Req.RequeueAtMS)
	w.PutString(req.Req.ClientID)
	return w.Buf, nil
}

// DecodeQueueUnclaimAndParkReq decodes QueueUnclaimAndParkReq from binary bytes.
func DecodeQueueUnclaimAndParkReq(b []byte) (QueueUnclaimAndParkReq, error) {
	r := NewBinReader(b)
	var req QueueUnclaimAndParkReq
	var err error
	if req.Header, err = r.getQueueClientHeader(); err != nil {
		return req, err
	}
	if req.Req.Pointer, err = r.getPointerKey(); err != nil {
		return req, err
	}
	n, err := r.GetUint32()
	if err != nil {
		return req, err
	}
	if uint64(n) > uint64(r.Remaining()/queueAckLeaseMinWireSize) || n > math.MaxInt32 {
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
	if req.Req.ParkWakeAtMS, err = r.GetInt64(); err != nil {
		return req, err
	}
	if req.Req.ParkTTLMS, err = r.GetInt64(); err != nil {
		return req, err
	}
	if req.Req.RequeueAtMS, err = r.GetInt64(); err != nil {
		return req, err
	}
	if req.Req.ClientID, err = r.GetString(); err != nil {
		return req, err
	}
	if err := r.CheckDone(); err != nil {
		return req, err
	}
	return req, nil
}

// EncodeQueueUnclaimAndParkResp encodes QueueUnclaimAndParkResp to compact binary form.
func EncodeQueueUnclaimAndParkResp(resp QueueUnclaimAndParkResp) ([]byte, error) {
	w := NewBinWriter(WireErrHint(resp.Err))
	w.PutWireError(resp.Err)
	return w.Buf, nil
}

// DecodeQueueUnclaimAndParkResp decodes QueueUnclaimAndParkResp from binary bytes.
func DecodeQueueUnclaimAndParkResp(b []byte) (QueueUnclaimAndParkResp, error) {
	r := NewBinReader(b)
	var resp QueueUnclaimAndParkResp
	var err error
	if resp.Err, err = r.GetWireError(); err != nil {
		return resp, err
	}
	if err := r.CheckDone(); err != nil {
		return resp, err
	}
	return resp, nil
}

// --- Shared Extended Queue Codec Helpers ---

func (w *BinWriter) putFloat64(v float64) {
	w.PutUint64(math.Float64bits(v))
}

func (r *BinReader) getFloat64() (float64, error) {
	bits, err := r.GetUint64()
	if err != nil {
		return 0, err
	}
	return math.Float64frombits(bits), nil
}

func (w *BinWriter) putScopePath(s stqueue.ScopePath) {
	w.putBytes16(s.L1)
	w.putBytes16(s.L2)
	w.putBytes16(s.L3)
	w.putBytes16(s.L4)
}

func (r *BinReader) getScopePath() (stqueue.ScopePath, error) {
	var s stqueue.ScopePath
	if r.Remaining() < queueScopePathWireSize {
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

func (w *BinWriter) putOptBytes16(b *[16]byte) {
	if b == nil {
		w.PutBool(false)
		return
	}
	w.PutBool(true)
	w.putBytes16(*b)
}

func (r *BinReader) getOptBytes16() (*[16]byte, error) {
	has, err := r.GetBool()
	if err != nil || !has {
		return nil, err
	}
	v, err := r.getBytes16()
	if err != nil {
		return nil, err
	}
	return &v, nil
}

func (w *BinWriter) putOptScopePath(s *stqueue.ScopePath) {
	if s == nil {
		w.PutBool(false)
		return
	}
	w.PutBool(true)
	w.putScopePath(*s)
}

func (r *BinReader) getOptScopePath() (*stqueue.ScopePath, error) {
	has, err := r.GetBool()
	if err != nil || !has {
		return nil, err
	}
	v, err := r.getScopePath()
	if err != nil {
		return nil, err
	}
	return &v, nil
}

func (w *BinWriter) putHLLRegs(regs *[stqueue.HLLRegisters]uint8) {
	w.Buf = append(w.Buf, regs[:]...)
}

func (r *BinReader) getHLLRegs() ([stqueue.HLLRegisters]uint8, error) {
	var regs [stqueue.HLLRegisters]uint8
	if r.Remaining() < stqueue.HLLRegisters {
		return regs, fmt.Errorf("%w: truncated HLL registers", ErrInvalidMessage)
	}
	copy(regs[:], r.B[r.Off:r.Off+stqueue.HLLRegisters])
	r.Off += stqueue.HLLRegisters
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

func EnqueueReqWireSize(r *stqueue.EnqueueReq) int {
	return QueueEnqueueReqMinWireSize + len(r.ItemID) + len(r.ConstraintKeys) + len(r.Payload) + len(r.KeySample)
}

func (w *BinWriter) putEnqueueReq(req stqueue.EnqueueReq) {
	w.putPointerKey(req.Pointer)
	w.PutBytes(req.ItemID)
	w.putBytes16(req.GroupID)
	w.PutInt64(req.AtMS)
	w.PutUint16(req.Flags)
	w.PutUint32(req.Attempt)
	w.PutUint16(req.PointerFlags)
	w.PutBool(req.Sequential)
	w.PutBytes(req.ConstraintKeys)
	w.PutBytes(req.Payload)
	w.PutUint64(req.RawKeyHash)
	w.PutBytes(req.KeySample)
	w.PutUint16(req.PriorityHint)
	w.PutUint64(req.PriorityVersion)
	w.PutUint8(req.PriorityScopeLevel)
	w.putBytes16(req.SingletonKeyHash)
	w.PutBool(req.HasSingletonKey)
	var flags uint8
	if req.TrackSingleton {
		flags |= QueueEnqueueFlagTrackSingleton
	}
	if req.FinalizeOnEmpty {
		flags |= QueueEnqueueFlagFinalizeOnEmpty
	}
	w.PutUint8(flags)
}

func (r *BinReader) getEnqueueReq() (stqueue.EnqueueReq, error) {
	return r.getEnqueueReqWithBorrow(false)
}

func (r *BinReader) getEnqueueReqWithBorrow(borrow bool) (stqueue.EnqueueReq, error) {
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
		if req.ItemID, err = r.GetBytes(); err != nil {
			return req, err
		}
	}
	if req.GroupID, err = r.getBytes16(); err != nil {
		return req, err
	}
	if req.AtMS, err = r.GetInt64(); err != nil {
		return req, err
	}
	if req.Flags, err = r.GetUint16(); err != nil {
		return req, err
	}
	if req.Attempt, err = r.GetUint32(); err != nil {
		return req, err
	}
	if req.PointerFlags, err = r.GetUint16(); err != nil {
		return req, err
	}
	if req.Sequential, err = r.GetBool(); err != nil {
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
		if req.ConstraintKeys, err = r.GetBytes(); err != nil {
			return req, err
		}
		if req.Payload, err = r.GetBytes(); err != nil {
			return req, err
		}
	}
	if req.RawKeyHash, err = r.GetUint64(); err != nil {
		return req, err
	}
	if borrow {
		if req.KeySample, err = r.getBytesBorrowed(); err != nil {
			return req, err
		}
	} else {
		if req.KeySample, err = r.GetBytes(); err != nil {
			return req, err
		}
	}
	if req.PriorityHint, err = r.GetUint16(); err != nil {
		return req, err
	}
	if req.PriorityVersion, err = r.GetUint64(); err != nil {
		return req, err
	}
	if req.PriorityScopeLevel, err = r.GetUint8(); err != nil {
		return req, err
	}
	if req.SingletonKeyHash, err = r.getBytes16(); err != nil {
		return req, err
	}
	if req.HasSingletonKey, err = r.GetBool(); err != nil {
		return req, err
	}
	flags, err := r.GetUint8()
	if err != nil {
		return req, err
	}
	req.TrackSingleton = flags&QueueEnqueueFlagTrackSingleton != 0
	req.FinalizeOnEmpty = flags&QueueEnqueueFlagFinalizeOnEmpty != 0
	return req, nil
}

func (w *BinWriter) putEnqueueResp(res stqueue.EnqueueResp) {
	w.PutUint64(res.LSN)
	w.putItemKey(res.ItemIDHash)
	w.putBytes16(res.ExistingGroupID)
}

func (r *BinReader) getEnqueueResp() (stqueue.EnqueueResp, error) {
	var res stqueue.EnqueueResp
	var err error
	if res.LSN, err = r.GetUint64(); err != nil {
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

func (w *BinWriter) putColdLocHint(h stqueue.ColdLocHint) {
	w.PutUint32(h.BlockID)
	w.PutUint64(h.BlockEpoch)
	w.PutUint16(h.SlotOrPage)
	w.PutUint8(uint8(h.BlockType))
	w.PutBool(h.Valid)
}

func (r *BinReader) getColdLocHint() (stqueue.ColdLocHint, error) {
	var h stqueue.ColdLocHint
	var err error
	if h.BlockID, err = r.GetUint32(); err != nil {
		return h, err
	}
	if h.BlockEpoch, err = r.GetUint64(); err != nil {
		return h, err
	}
	if h.SlotOrPage, err = r.GetUint16(); err != nil {
		return h, err
	}
	bt, err := r.GetUint8()
	if err != nil {
		return h, err
	}
	h.BlockType = stqueue.BlockType(bt)
	if h.Valid, err = r.GetBool(); err != nil {
		return h, err
	}
	return h, nil
}

func (w *BinWriter) putGroupJobSummary(s stqueue.GroupJobSummary) {
	w.putItemKey(s.ItemIDHash)
	w.putBytes16([16]byte(s.PointerHash))
	w.putPointerKey(s.Pointer)
	w.PutInt64(s.AtMS)
	w.PutUint64(s.EnqueueLSN)
	w.PutBool(s.InProg)
	w.PutBool(s.InL0)
	w.PutBool(s.InCold)
	w.putColdLocHint(s.ColdLoc)
}

func (r *BinReader) getGroupJobSummary() (stqueue.GroupJobSummary, error) {
	var s stqueue.GroupJobSummary
	var err error
	if s.ItemIDHash, err = r.getItemKey(); err != nil {
		return s, err
	}
	ph, err := r.getBytes16()
	if err != nil {
		return s, err
	}
	s.PointerHash = stqueue.PointerHash(ph)
	if s.Pointer, err = r.getPointerKey(); err != nil {
		return s, err
	}
	if s.AtMS, err = r.GetInt64(); err != nil {
		return s, err
	}
	if s.EnqueueLSN, err = r.GetUint64(); err != nil {
		return s, err
	}
	if s.InProg, err = r.GetBool(); err != nil {
		return s, err
	}
	if s.InL0, err = r.GetBool(); err != nil {
		return s, err
	}
	if s.InCold, err = r.GetBool(); err != nil {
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
		sz += QueueTopKeyEntryMinWireSize + len(entries[i].KeySample)
	}
	return sz, nil
}

func (w *BinWriter) putTopKeySlice(entries []stqueue.TopKeyEntry) {
	w.PutUint32(uint32(len(entries)))
	for i := range entries {
		e := &entries[i]
		w.PutUint64(e.KeyHash)
		w.PutBytes(e.KeySample)
		w.PutUint64(e.Count)
		w.PutUint64(e.Error)
	}
}

func (r *BinReader) getTopKeySlice() ([]stqueue.TopKeyEntry, error) {
	n, err := r.GetUint32()
	if err != nil {
		return nil, err
	}
	if uint64(n) > uint64(r.Remaining()/QueueTopKeyEntryMinWireSize) || n > math.MaxInt32 {
		return nil, fmt.Errorf("%w: implausible top key count %d", ErrInvalidMessage, n)
	}
	if n == 0 {
		return nil, nil
	}
	out := make([]stqueue.TopKeyEntry, n)
	for i := range n {
		if out[i].KeyHash, err = r.GetUint64(); err != nil {
			return nil, err
		}
		if out[i].KeySample, err = r.GetBytes(); err != nil {
			return nil, err
		}
		if out[i].Count, err = r.GetUint64(); err != nil {
			return nil, err
		}
		if out[i].Error, err = r.GetUint64(); err != nil {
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

func QueueStoredItemWireSize(it *stqueue.StoredItem) int {
	return queueStoredItemMinWireSize + len(it.ItemID) + len(it.ConstraintKeys) + len(it.Payload) + len(it.ClientID)
}

func (w *BinWriter) putStoredItem(it stqueue.StoredItem) {
	w.putPointerKey(it.Pointer)
	w.PutBytes(it.ItemID)
	w.putItemKey(it.ItemIDHash)
	w.putBytes16(it.GroupID)
	w.PutInt64(it.AtMS)
	w.PutUint64(it.EnqueueLSN)
	w.PutUint16(it.Flags)
	w.PutBytes(it.ConstraintKeys)
	w.PutBytes(it.Payload)
	w.PutUint32(it.Attempt)
	w.PutUint32(it.ScavengeCount)
	w.PutUint32(it.ProvisionalExpiries)
	w.PutBool(it.InProgress)
	w.PutUint64(it.LeaseToken)
	w.putLogicalLeaseToken(it.LogicalToken)
	w.PutInt64(it.LeaseExpiresAtMS)
	w.PutString(it.ClientID)
	w.PutBool(it.Provisional)
	w.PutUint8(uint8(it.Location))
}

func (r *BinReader) getStoredItem() (stqueue.StoredItem, error) {
	var it stqueue.StoredItem
	var err error
	if it.Pointer, err = r.getPointerKey(); err != nil {
		return it, err
	}
	if it.ItemID, err = r.GetBytes(); err != nil {
		return it, err
	}
	if it.ItemIDHash, err = r.getItemKey(); err != nil {
		return it, err
	}
	if it.GroupID, err = r.getBytes16(); err != nil {
		return it, err
	}
	if it.AtMS, err = r.GetInt64(); err != nil {
		return it, err
	}
	if it.EnqueueLSN, err = r.GetUint64(); err != nil {
		return it, err
	}
	if it.Flags, err = r.GetUint16(); err != nil {
		return it, err
	}
	if it.ConstraintKeys, err = r.GetBytes(); err != nil {
		return it, err
	}
	if it.Payload, err = r.GetBytes(); err != nil {
		return it, err
	}
	if it.Attempt, err = r.GetUint32(); err != nil {
		return it, err
	}
	if it.ScavengeCount, err = r.GetUint32(); err != nil {
		return it, err
	}
	if it.ProvisionalExpiries, err = r.GetUint32(); err != nil {
		return it, err
	}
	if it.InProgress, err = r.GetBool(); err != nil {
		return it, err
	}
	if it.LeaseToken, err = r.GetUint64(); err != nil {
		return it, err
	}
	if it.LogicalToken, err = r.GetLogicalLeaseToken(); err != nil {
		return it, err
	}
	if it.LeaseExpiresAtMS, err = r.GetInt64(); err != nil {
		return it, err
	}
	if it.ClientID, err = r.GetString(); err != nil {
		return it, err
	}
	if it.Provisional, err = r.GetBool(); err != nil {
		return it, err
	}
	loc, err := r.GetUint8()
	if err != nil {
		return it, err
	}
	it.Location = stqueue.ItemLocation(loc)
	return it, nil
}

func BucketRankingEntryWireSize(e *stqueue.BucketRankingEntry) (int, error) {
	if uint64(len(e.BurndownSource)) > math.MaxUint32 {
		return 0, fmt.Errorf("%w: burndown source exceeds uint32", ErrInvalidMessage)
	}
	tkSize, err := topKeySliceWireSize(e.TopKeys)
	if err != nil {
		return 0, err
	}
	return QueueBucketRankingMinWireSize - 4 + tkSize + len(e.BurndownSource), nil
}

func (w *BinWriter) putBucketRankingEntry(e stqueue.BucketRankingEntry) {
	w.putPointerKey(e.Pointer)
	w.PutInt64(e.Depth)
	w.PutInt64(e.HotCount)
	w.PutInt64(e.L0Count)
	w.PutInt64(e.ColdCount)
	w.PutInt64(e.InProgCount)
	w.PutBool(e.Parked)
	w.PutInt64(e.ParkWakeAtMS)
	w.PutInt64(e.NextAtMS)
	w.putFloat64(e.EstCardinality)
	w.putTopKeySlice(e.TopKeys)
	w.PutUint64(e.TotalObserved)
	w.putFloat64(e.MeanExecTimeMS)
	w.putFloat64(e.CompletionRate)
	w.putFloat64(e.EstBurndownSec)
	w.PutBool(e.BurndownKnown)
	w.PutString(e.BurndownSource)
}

func (r *BinReader) getBucketRankingEntry() (stqueue.BucketRankingEntry, error) {
	var e stqueue.BucketRankingEntry
	var err error
	if e.Pointer, err = r.getPointerKey(); err != nil {
		return e, err
	}
	if e.Depth, err = r.GetInt64(); err != nil {
		return e, err
	}
	if e.HotCount, err = r.GetInt64(); err != nil {
		return e, err
	}
	if e.L0Count, err = r.GetInt64(); err != nil {
		return e, err
	}
	if e.ColdCount, err = r.GetInt64(); err != nil {
		return e, err
	}
	if e.InProgCount, err = r.GetInt64(); err != nil {
		return e, err
	}
	if e.Parked, err = r.GetBool(); err != nil {
		return e, err
	}
	if e.ParkWakeAtMS, err = r.GetInt64(); err != nil {
		return e, err
	}
	if e.NextAtMS, err = r.GetInt64(); err != nil {
		return e, err
	}
	if e.EstCardinality, err = r.getFloat64(); err != nil {
		return e, err
	}
	if e.TopKeys, err = r.getTopKeySlice(); err != nil {
		return e, err
	}
	if e.TotalObserved, err = r.GetUint64(); err != nil {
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
	if e.BurndownKnown, err = r.GetBool(); err != nil {
		return e, err
	}
	if e.BurndownSource, err = r.GetString(); err != nil {
		return e, err
	}
	return e, nil
}

func (w *BinWriter) putBucketRankingSlice(entries []stqueue.BucketRankingEntry) {
	w.PutUint32(uint32(len(entries)))
	for i := range entries {
		w.putBucketRankingEntry(entries[i])
	}
}

func (r *BinReader) getBucketRankingSlice() ([]stqueue.BucketRankingEntry, error) {
	n, err := r.GetUint32()
	if err != nil {
		return nil, err
	}
	if uint64(n) > uint64(r.Remaining()/QueueBucketRankingMinWireSize) || n > math.MaxInt32 {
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

func (w *BinWriter) putBucketInspection(bi stqueue.BucketInspection) {
	w.putBucketRankingEntry(bi.BucketRankingEntry)
	w.PutUint16(bi.Priority)
	w.PutBool(bi.Paused)
}

func (r *BinReader) getBucketInspection() (stqueue.BucketInspection, error) {
	var bi stqueue.BucketInspection
	var err error
	if bi.BucketRankingEntry, err = r.getBucketRankingEntry(); err != nil {
		return bi, err
	}
	if bi.Priority, err = r.GetUint16(); err != nil {
		return bi, err
	}
	if bi.Paused, err = r.GetBool(); err != nil {
		return bi, err
	}
	return bi, nil
}

func (w *BinWriter) putPointerSummary(p stqueue.PointerSummary) {
	w.putPointerKey(p.Pointer)
	w.PutInt64(p.MinAtMS)
	w.PutInt64(p.HotCount)
	w.PutInt64(p.L0Count)
	w.PutInt64(p.ColdCount)
	w.PutInt64(p.ColdWheelCount)
	w.PutInt64(p.InProgCount)
	w.PutInt64(p.ProvisionalCount)
	w.PutBool(p.AwaitingConfirm)
	w.PutInt64(p.ProvisionalLeaseUntilMS)
	w.PutBool(p.Parked)
	w.PutInt64(p.ParkWakeAtMS)
	w.PutBool(p.Paused)
	w.PutBool(p.Sequential)
}

func (r *BinReader) getPointerSummary() (stqueue.PointerSummary, error) {
	var p stqueue.PointerSummary
	var err error
	if p.Pointer, err = r.getPointerKey(); err != nil {
		return p, err
	}
	if p.MinAtMS, err = r.GetInt64(); err != nil {
		return p, err
	}
	if p.HotCount, err = r.GetInt64(); err != nil {
		return p, err
	}
	if p.L0Count, err = r.GetInt64(); err != nil {
		return p, err
	}
	if p.ColdCount, err = r.GetInt64(); err != nil {
		return p, err
	}
	if p.ColdWheelCount, err = r.GetInt64(); err != nil {
		return p, err
	}
	if p.InProgCount, err = r.GetInt64(); err != nil {
		return p, err
	}
	if p.ProvisionalCount, err = r.GetInt64(); err != nil {
		return p, err
	}
	if p.AwaitingConfirm, err = r.GetBool(); err != nil {
		return p, err
	}
	if p.ProvisionalLeaseUntilMS, err = r.GetInt64(); err != nil {
		return p, err
	}
	if p.Parked, err = r.GetBool(); err != nil {
		return p, err
	}
	if p.ParkWakeAtMS, err = r.GetInt64(); err != nil {
		return p, err
	}
	if p.Paused, err = r.GetBool(); err != nil {
		return p, err
	}
	if p.Sequential, err = r.GetBool(); err != nil {
		return p, err
	}
	return p, nil
}

func (w *BinWriter) putReadyEvent(ev stqueue.ReadyEvent) {
	w.PutUint8(uint8(ev.Kind))
	w.putPointerKey(ev.Pointer)
	w.PutInt64(ev.MinAtMS)
	w.PutInt64(ev.Count)
	w.PutInt64(ev.WakeAtMS)
	w.PutUint16(ev.Priority)
	w.PutInt64(ev.ProvisionalCount)
	w.PutBool(ev.AwaitingConfirm)
	w.PutInt64(ev.ProvisionalLeaseUntilMS)
}

func (r *BinReader) getReadyEvent() (stqueue.ReadyEvent, error) {
	var ev stqueue.ReadyEvent
	var err error
	kind, err := r.GetUint8()
	if err != nil {
		return ev, err
	}
	ev.Kind = stqueue.ReadyEventKind(kind)
	if ev.Pointer, err = r.getPointerKey(); err != nil {
		return ev, err
	}
	if ev.MinAtMS, err = r.GetInt64(); err != nil {
		return ev, err
	}
	if ev.Count, err = r.GetInt64(); err != nil {
		return ev, err
	}
	if ev.WakeAtMS, err = r.GetInt64(); err != nil {
		return ev, err
	}
	if ev.Priority, err = r.GetUint16(); err != nil {
		return ev, err
	}
	if ev.ProvisionalCount, err = r.GetInt64(); err != nil {
		return ev, err
	}
	if ev.AwaitingConfirm, err = r.GetBool(); err != nil {
		return ev, err
	}
	if ev.ProvisionalLeaseUntilMS, err = r.GetInt64(); err != nil {
		return ev, err
	}
	return ev, nil
}

func (w *BinWriter) putLittlesLawMetrics(m stqueue.LittlesLawMetrics) {
	w.putScopePath(m.Scope)
	w.PutInt64(m.BacklogSize)
	w.PutInt64(m.InProgCount)
	w.PutInt64(m.TotalWIP)
	w.PutInt64(m.EnqueueCount)
	w.PutInt64(m.ClaimCount)
	w.PutInt64(m.AckCount)
	w.PutInt64(m.ScavengeCount)
	w.PutInt64(m.SumSystemWaitMS)
	w.PutInt64(m.SumSojournWaitMS)
	w.PutInt64(m.SumQueueWaitMS)
	w.PutInt64(m.SumExecTimeMS)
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

func (r *BinReader) getLittlesLawMetrics() (stqueue.LittlesLawMetrics, error) {
	var m stqueue.LittlesLawMetrics
	var err error
	if m.Scope, err = r.getScopePath(); err != nil {
		return m, err
	}
	if m.BacklogSize, err = r.GetInt64(); err != nil {
		return m, err
	}
	if m.InProgCount, err = r.GetInt64(); err != nil {
		return m, err
	}
	if m.TotalWIP, err = r.GetInt64(); err != nil {
		return m, err
	}
	if m.EnqueueCount, err = r.GetInt64(); err != nil {
		return m, err
	}
	if m.ClaimCount, err = r.GetInt64(); err != nil {
		return m, err
	}
	if m.AckCount, err = r.GetInt64(); err != nil {
		return m, err
	}
	if m.ScavengeCount, err = r.GetInt64(); err != nil {
		return m, err
	}
	if m.SumSystemWaitMS, err = r.GetInt64(); err != nil {
		return m, err
	}
	if m.SumSojournWaitMS, err = r.GetInt64(); err != nil {
		return m, err
	}
	if m.SumQueueWaitMS, err = r.GetInt64(); err != nil {
		return m, err
	}
	if m.SumExecTimeMS, err = r.GetInt64(); err != nil {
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

func (w *BinWriter) putLittlesLawSlice(entries []stqueue.LittlesLawMetrics) {
	w.PutUint32(uint32(len(entries)))
	for i := range entries {
		w.putLittlesLawMetrics(entries[i])
	}
}

func (r *BinReader) getLittlesLawSlice() ([]stqueue.LittlesLawMetrics, error) {
	n, err := r.GetUint32()
	if err != nil {
		return nil, err
	}
	if uint64(n) > uint64(r.Remaining()/QueueLittlesLawWireSize) || n > math.MaxInt32 {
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
	return AppendQueueCommitLeaseReq(nil, req)
}

func AppendQueueCommitLeaseReq(dst []byte, req QueueCommitLeaseReq) ([]byte, error) {
	if uint64(len(req.Req.Ack.ClientID)) > math.MaxUint32 || uint64(len(req.Req.Next)) > math.MaxUint32 {
		return nil, fmt.Errorf("%w: queue commit lease field exceeds uint32", ErrInvalidMessage)
	}
	if err := validateLogicalLeaseTokenWire(req.Req.Ack.LogicalToken); err != nil {
		return nil, err
	}
	hint := QueueClientHeaderSize + queueAckLeaseMinWireSize + len(req.Req.Ack.ClientID) + 4
	for i := range req.Req.Next {
		if err := validateEnqueueReqFields(&req.Req.Next[i]); err != nil {
			return nil, err
		}
		hint += EnqueueReqWireSize(&req.Req.Next[i])
	}
	w := newBinWriterInto(dst, hint)
	w.putQueueClientHeader(req.Header)
	w.putAckLeaseReq(req.Req.Ack)
	w.PutUint32(uint32(len(req.Req.Next)))
	for i := range req.Req.Next {
		w.putEnqueueReq(req.Req.Next[i])
	}
	return w.Buf, nil
}

func DecodeQueueCommitLeaseReq(b []byte) (QueueCommitLeaseReq, error) {
	return decodeQueueCommitLeaseReq(b, false)
}

// decodeQueueCommitLeaseReqBorrowed decodes QueueCommitLeaseReq while borrowing
// ItemID, ConstraintKeys, Payload, and KeySample of each Next enqueue directly
// from b. Callers must not retain those slices after b is reused or released.
func DecodeQueueCommitLeaseReqBorrowed(b []byte) (QueueCommitLeaseReq, error) {
	return decodeQueueCommitLeaseReq(b, true)
}

func decodeQueueCommitLeaseReq(b []byte, borrow bool) (QueueCommitLeaseReq, error) {
	r := NewBinReader(b)
	var req QueueCommitLeaseReq
	var err error
	if req.Header, err = r.getQueueClientHeader(); err != nil {
		return req, err
	}
	if req.Req.Ack, err = r.getAckLeaseReq(); err != nil {
		return req, err
	}
	n, err := r.GetUint32()
	if err != nil {
		return req, err
	}
	if uint64(n) > uint64(r.Remaining()/QueueEnqueueReqMinWireSize) || n > math.MaxInt32 {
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
	if err := r.CheckDone(); err != nil {
		return req, err
	}
	return req, nil
}

func EncodeQueueCommitLeaseResp(resp QueueCommitLeaseResp) ([]byte, error) {
	return appendQueueCommitLeaseResp(nil, resp)
}

func queueCommitLeaseRespHint(resp *QueueCommitLeaseResp) (int, error) {
	if resp.Err.Code != WireErrNone {
		return WireErrHint(resp.Err), nil
	}
	if uint64(len(resp.Results)) > math.MaxUint32 {
		return 0, fmt.Errorf("%w: queue commit lease results count %d exceeds uint32", ErrInvalidMessage, len(resp.Results))
	}
	return WireErrHint(resp.Err) + 4 + len(resp.Results)*queueEnqueueRespWireSize, nil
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
	w.PutWireError(resp.Err)
	if resp.Err.Code != WireErrNone {
		return w.Buf
	}
	w.PutUint32(uint32(len(resp.Results)))
	for i := range resp.Results {
		w.putEnqueueResp(resp.Results[i])
	}
	return w.Buf
}

func EncodeQueueCommitLeaseRespMaybePooled(poolResp bool, resp QueueCommitLeaseResp) ([]byte, *[]byte, error) {
	hint, err := queueCommitLeaseRespHint(&resp)
	if err != nil {
		return nil, nil, err
	}
	if !poolResp {
		return appendQueueCommitLeaseRespWithHint(nil, resp, hint), nil, nil
	}
	bp := AcquireBinBuf(hint)
	b := appendQueueCommitLeaseRespWithHint((*bp)[:0], resp, hint)
	*bp = b
	return b, bp, nil
}

func DecodeQueueCommitLeaseResp(b []byte) (QueueCommitLeaseResp, error) {
	r := NewBinReader(b)
	var resp QueueCommitLeaseResp
	var err error
	if resp.Err, err = r.GetWireError(); err != nil {
		return resp, err
	}
	if resp.Err.Code == WireErrNone {
		n, err := r.GetUint32()
		if err != nil {
			return resp, err
		}
		if uint64(n) > uint64(r.Remaining()/queueEnqueueRespWireSize) || n > math.MaxInt32 {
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
	if err := r.CheckDone(); err != nil {
		return resp, err
	}
	return resp, nil
}

// --- QueueCancelItem ---

func EncodeQueueCancelItemReq(req QueueCancelItemReq) ([]byte, error) {
	return AppendQueueCancelItemReq(nil, req)
}

func AppendQueueCancelItemReq(dst []byte, req QueueCancelItemReq) ([]byte, error) {
	w := newBinWriterInto(dst, QueueClientHeaderSize+QueuePointerKeyWireSize+QueueItemKeyWireSize+16)
	w.putQueueClientHeader(req.Header)
	w.putPointerKey(req.Req.Pointer)
	w.putItemKey(req.Req.ItemIDHash)
	w.putBytes16(req.Req.GroupID)
	return w.Buf, nil
}

func DecodeQueueCancelItemReq(b []byte) (QueueCancelItemReq, error) {
	r := NewBinReader(b)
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
	if err := r.CheckDone(); err != nil {
		return req, err
	}
	return req, nil
}

func EncodeQueueCancelItemResp(resp QueueCancelItemResp) ([]byte, error) {
	w := NewBinWriter(WireErrHint(resp.Err))
	w.PutWireError(resp.Err)
	return w.Buf, nil
}

func DecodeQueueCancelItemResp(b []byte) (QueueCancelItemResp, error) {
	r := NewBinReader(b)
	var resp QueueCancelItemResp
	var err error
	if resp.Err, err = r.GetWireError(); err != nil {
		return resp, err
	}
	if err := r.CheckDone(); err != nil {
		return resp, err
	}
	return resp, nil
}

// --- QueueCancelPointer ---

func EncodeQueueCancelPointerReq(req QueueCancelPointerReq) ([]byte, error) {
	return AppendQueueCancelPointerReq(nil, req)
}

func AppendQueueCancelPointerReq(dst []byte, req QueueCancelPointerReq) ([]byte, error) {
	w := newBinWriterInto(dst, QueueClientHeaderSize+QueuePointerKeyWireSize)
	w.putQueueClientHeader(req.Header)
	w.putPointerKey(req.Pointer)
	return w.Buf, nil
}

func DecodeQueueCancelPointerReq(b []byte) (QueueCancelPointerReq, error) {
	r := NewBinReader(b)
	var req QueueCancelPointerReq
	var err error
	if req.Header, err = r.getQueueClientHeader(); err != nil {
		return req, err
	}
	if req.Pointer, err = r.getPointerKey(); err != nil {
		return req, err
	}
	if err := r.CheckDone(); err != nil {
		return req, err
	}
	return req, nil
}

func EncodeQueueCancelPointerResp(resp QueueCancelPointerResp) ([]byte, error) {
	w := NewBinWriter(WireErrHint(resp.Err))
	w.PutWireError(resp.Err)
	return w.Buf, nil
}

func DecodeQueueCancelPointerResp(b []byte) (QueueCancelPointerResp, error) {
	r := NewBinReader(b)
	var resp QueueCancelPointerResp
	var err error
	if resp.Err, err = r.GetWireError(); err != nil {
		return resp, err
	}
	if err := r.CheckDone(); err != nil {
		return resp, err
	}
	return resp, nil
}

// --- QueueCancelGroup ---

func EncodeQueueCancelGroupReq(req QueueCancelGroupReq) ([]byte, error) {
	return AppendQueueCancelGroupReq(nil, req)
}

func AppendQueueCancelGroupReq(dst []byte, req QueueCancelGroupReq) ([]byte, error) {
	w := newBinWriterInto(dst, QueueClientHeaderSize+32)
	w.putQueueClientHeader(req.Header)
	w.putBytes16(req.Req.GroupID)
	w.putBytes16(req.Req.GroupScope)
	return w.Buf, nil
}

func DecodeQueueCancelGroupReq(b []byte) (QueueCancelGroupReq, error) {
	r := NewBinReader(b)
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
	if err := r.CheckDone(); err != nil {
		return req, err
	}
	return req, nil
}

func EncodeQueueCancelGroupResp(resp QueueCancelGroupResp) ([]byte, error) {
	w := NewBinWriter(WireErrHint(resp.Err))
	w.PutWireError(resp.Err)
	return w.Buf, nil
}

func DecodeQueueCancelGroupResp(b []byte) (QueueCancelGroupResp, error) {
	r := NewBinReader(b)
	var resp QueueCancelGroupResp
	var err error
	if resp.Err, err = r.GetWireError(); err != nil {
		return resp, err
	}
	if err := r.CheckDone(); err != nil {
		return resp, err
	}
	return resp, nil
}

// --- QueueBulkCancel ---

func EncodeQueueBulkCancelReq(req QueueBulkCancelReq) ([]byte, error) {
	return AppendQueueBulkCancelReq(nil, req)
}

func AppendQueueBulkCancelReq(dst []byte, req QueueBulkCancelReq) ([]byte, error) {
	w := newBinWriterInto(dst, QueueClientHeaderSize+16+8+8)
	w.putQueueClientHeader(req.Header)
	w.putBytes16(req.Req.GroupScope)
	w.PutInt64(req.Req.StartMS)
	w.PutInt64(req.Req.EndMS)
	return w.Buf, nil
}

func DecodeQueueBulkCancelReq(b []byte) (QueueBulkCancelReq, error) {
	r := NewBinReader(b)
	var req QueueBulkCancelReq
	var err error
	if req.Header, err = r.getQueueClientHeader(); err != nil {
		return req, err
	}
	if req.Req.GroupScope, err = r.getBytes16(); err != nil {
		return req, err
	}
	if req.Req.StartMS, err = r.GetInt64(); err != nil {
		return req, err
	}
	if req.Req.EndMS, err = r.GetInt64(); err != nil {
		return req, err
	}
	if err := r.CheckDone(); err != nil {
		return req, err
	}
	return req, nil
}

func EncodeQueueBulkCancelResp(resp QueueBulkCancelResp) ([]byte, error) {
	w := NewBinWriter(WireErrHint(resp.Err))
	w.PutWireError(resp.Err)
	return w.Buf, nil
}

func DecodeQueueBulkCancelResp(b []byte) (QueueBulkCancelResp, error) {
	r := NewBinReader(b)
	var resp QueueBulkCancelResp
	var err error
	if resp.Err, err = r.GetWireError(); err != nil {
		return resp, err
	}
	if err := r.CheckDone(); err != nil {
		return resp, err
	}
	return resp, nil
}

// --- QueueParkBucket ---

func EncodeQueueParkBucketReq(req QueueParkBucketReq) ([]byte, error) {
	return AppendQueueParkBucketReq(nil, req)
}

func AppendQueueParkBucketReq(dst []byte, req QueueParkBucketReq) ([]byte, error) {
	w := newBinWriterInto(dst, QueueClientHeaderSize+QueuePointerKeyWireSize+16)
	w.putQueueClientHeader(req.Header)
	w.putPointerKey(req.Req.Pointer)
	w.PutInt64(req.Req.WakeAtMS)
	w.PutInt64(req.Req.TTLMS)
	return w.Buf, nil
}

func DecodeQueueParkBucketReq(b []byte) (QueueParkBucketReq, error) {
	r := NewBinReader(b)
	var req QueueParkBucketReq
	var err error
	if req.Header, err = r.getQueueClientHeader(); err != nil {
		return req, err
	}
	if req.Req.Pointer, err = r.getPointerKey(); err != nil {
		return req, err
	}
	if req.Req.WakeAtMS, err = r.GetInt64(); err != nil {
		return req, err
	}
	if req.Req.TTLMS, err = r.GetInt64(); err != nil {
		return req, err
	}
	if err := r.CheckDone(); err != nil {
		return req, err
	}
	return req, nil
}

func EncodeQueueParkBucketResp(resp QueueParkBucketResp) ([]byte, error) {
	w := NewBinWriter(WireErrHint(resp.Err))
	w.PutWireError(resp.Err)
	return w.Buf, nil
}

func DecodeQueueParkBucketResp(b []byte) (QueueParkBucketResp, error) {
	r := NewBinReader(b)
	var resp QueueParkBucketResp
	var err error
	if resp.Err, err = r.GetWireError(); err != nil {
		return resp, err
	}
	if err := r.CheckDone(); err != nil {
		return resp, err
	}
	return resp, nil
}

// --- QueueWakeGroup ---

func EncodeQueueWakeGroupReq(req QueueWakeGroupReq) ([]byte, error) {
	return AppendQueueWakeGroupReq(nil, req)
}

func AppendQueueWakeGroupReq(dst []byte, req QueueWakeGroupReq) ([]byte, error) {
	hint := QueueClientHeaderSize + 16 + 1
	if req.Req.Pointer != nil {
		hint += QueuePointerKeyWireSize
	}
	w := newBinWriterInto(dst, hint)
	w.putQueueClientHeader(req.Header)
	w.putBytes16(req.Req.GroupScope)
	w.putOptPointerKey(req.Req.Pointer)
	return w.Buf, nil
}

func DecodeQueueWakeGroupReq(b []byte) (QueueWakeGroupReq, error) {
	r := NewBinReader(b)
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
	if err := r.CheckDone(); err != nil {
		return req, err
	}
	return req, nil
}

func EncodeQueueWakeGroupResp(resp QueueWakeGroupResp) ([]byte, error) {
	w := NewBinWriter(WireErrHint(resp.Err))
	w.PutWireError(resp.Err)
	return w.Buf, nil
}

func DecodeQueueWakeGroupResp(b []byte) (QueueWakeGroupResp, error) {
	r := NewBinReader(b)
	var resp QueueWakeGroupResp
	var err error
	if resp.Err, err = r.GetWireError(); err != nil {
		return resp, err
	}
	if err := r.CheckDone(); err != nil {
		return resp, err
	}
	return resp, nil
}

// --- QueueScavenge ---

func EncodeQueueScavengeReq(req QueueScavengeReq) ([]byte, error) {
	return AppendQueueScavengeReq(nil, req)
}

func AppendQueueScavengeReq(dst []byte, req QueueScavengeReq) ([]byte, error) {
	w := newBinWriterInto(dst, QueueClientHeaderSize+16)
	w.putQueueClientHeader(req.Header)
	w.PutInt64(int64(req.Req.MaxItems))
	w.PutInt64(req.Req.RequeueDelayMS)
	return w.Buf, nil
}

func DecodeQueueScavengeReq(b []byte) (QueueScavengeReq, error) {
	r := NewBinReader(b)
	var req QueueScavengeReq
	var err error
	if req.Header, err = r.getQueueClientHeader(); err != nil {
		return req, err
	}
	maxItems, err := r.GetInt64()
	if err != nil {
		return req, err
	}
	req.Req.MaxItems = int(maxItems)
	if req.Req.RequeueDelayMS, err = r.GetInt64(); err != nil {
		return req, err
	}
	if err := r.CheckDone(); err != nil {
		return req, err
	}
	return req, nil
}

func EncodeQueueScavengeResp(resp QueueScavengeResp) ([]byte, error) {
	hint := WireErrHint(resp.Err)
	if resp.Err.Code == WireErrNone {
		hint += 5 * 8
	}
	w := NewBinWriter(hint)
	w.PutWireError(resp.Err)
	if resp.Err.Code == WireErrNone {
		w.PutInt64(int64(resp.Resp.Requeued))
		w.PutInt64(int64(resp.Resp.ProvisionalRequeued))
		w.PutInt64(int64(resp.Resp.ConfirmedRequeued))
		w.PutInt64(int64(resp.Resp.DroppedCanceled))
		w.PutInt64(int64(resp.Resp.ScavengeDropped))
	}
	return w.Buf, nil
}

func DecodeQueueScavengeResp(b []byte) (QueueScavengeResp, error) {
	r := NewBinReader(b)
	var resp QueueScavengeResp
	var err error
	if resp.Err, err = r.GetWireError(); err != nil {
		return resp, err
	}
	if resp.Err.Code == WireErrNone {
		var v int64
		if v, err = r.GetInt64(); err != nil {
			return resp, err
		}
		resp.Resp.Requeued = int(v)
		if v, err = r.GetInt64(); err != nil {
			return resp, err
		}
		resp.Resp.ProvisionalRequeued = int(v)
		if v, err = r.GetInt64(); err != nil {
			return resp, err
		}
		resp.Resp.ConfirmedRequeued = int(v)
		if v, err = r.GetInt64(); err != nil {
			return resp, err
		}
		resp.Resp.DroppedCanceled = int(v)
		if v, err = r.GetInt64(); err != nil {
			return resp, err
		}
		resp.Resp.ScavengeDropped = int(v)
	}
	if err := r.CheckDone(); err != nil {
		return resp, err
	}
	return resp, nil
}

// --- QueueItemsByGroup ---

func EncodeQueueItemsByGroupReq(req QueueItemsByGroupReq) ([]byte, error) {
	return AppendQueueItemsByGroupReq(nil, req)
}

func AppendQueueItemsByGroupReq(dst []byte, req QueueItemsByGroupReq) ([]byte, error) {
	w := newBinWriterInto(dst, QueueClientHeaderSize+32+1+QueueItemKeyWireSize)
	w.putQueueClientHeader(req.Header)
	w.putBytes16(req.Req.GroupID)
	w.putBytes16(req.Req.GroupScope)
	w.PutBool(req.HasAfterCursor)
	w.putItemKey(req.AfterItemIDHash)
	return w.Buf, nil
}

func DecodeQueueItemsByGroupReq(b []byte) (QueueItemsByGroupReq, error) {
	r := NewBinReader(b)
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
	if req.HasAfterCursor, err = r.GetBool(); err != nil {
		return req, err
	}
	if req.AfterItemIDHash, err = r.getItemKey(); err != nil {
		return req, err
	}
	if err := r.CheckDone(); err != nil {
		return req, err
	}
	return req, nil
}

func EncodeQueueItemsByGroupResp(resp QueueItemsByGroupResp) ([]byte, error) {
	if resp.Err.Code != WireErrNone {
		w := NewBinWriter(WireErrHint(resp.Err))
		w.PutWireError(resp.Err)
		return w.Buf, nil
	}
	if uint64(len(resp.Items)) > math.MaxUint32 {
		return nil, fmt.Errorf("%w: items by group count %d exceeds uint32", ErrInvalidMessage, len(resp.Items))
	}
	w := NewBinWriter(WireErrHint(resp.Err) + 16 + 1 + 4 + len(resp.Items)*QueueGroupJobSummaryWireSize)
	w.PutWireError(resp.Err)
	w.putBytes16(resp.GroupID)
	w.PutBool(resp.Truncated)
	w.PutUint32(uint32(len(resp.Items)))
	for i := range resp.Items {
		w.putGroupJobSummary(resp.Items[i])
	}
	return w.Buf, nil
}

func DecodeQueueItemsByGroupResp(b []byte) (QueueItemsByGroupResp, error) {
	r := NewBinReader(b)
	var resp QueueItemsByGroupResp
	var err error
	if resp.Err, err = r.GetWireError(); err != nil {
		return resp, err
	}
	if resp.Err.Code == WireErrNone {
		if resp.GroupID, err = r.getBytes16(); err != nil {
			return resp, err
		}
		if resp.Truncated, err = r.GetBool(); err != nil {
			return resp, err
		}
		n, err := r.GetUint32()
		if err != nil {
			return resp, err
		}
		if uint64(n) > uint64(r.Remaining()/QueueGroupJobSummaryWireSize) || n > math.MaxInt32 {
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
	if err := r.CheckDone(); err != nil {
		return resp, err
	}
	return resp, nil
}

// --- QueueStats ---

func EncodeQueueStatsReq(req QueueStatsReq) ([]byte, error) {
	return AppendQueueStatsReq(nil, req)
}

func AppendQueueStatsReq(dst []byte, req QueueStatsReq) ([]byte, error) {
	w := newBinWriterInto(dst, QueueClientHeaderSize)
	w.putQueueClientHeader(req.Header)
	return w.Buf, nil
}

func DecodeQueueStatsReq(b []byte) (QueueStatsReq, error) {
	r := NewBinReader(b)
	var req QueueStatsReq
	var err error
	if req.Header, err = r.getQueueClientHeader(); err != nil {
		return req, err
	}
	if err := r.CheckDone(); err != nil {
		return req, err
	}
	return req, nil
}

func EncodeQueueStatsResp(resp QueueStatsResp) ([]byte, error) {
	hint := WireErrHint(resp.Err)
	if resp.Err.Code == WireErrNone {
		hint += 21 * 8
	}
	w := NewBinWriter(hint)
	w.PutWireError(resp.Err)
	if resp.Err.Code == WireErrNone {
		s := resp.Stats
		w.PutInt64(s.BacklogSize)
		w.PutInt64(s.InProgCount)
		w.PutInt64(s.ReadyPointerCount)
		w.PutInt64(s.ParkedPointerCount)
		w.PutInt64(s.HotItemCount)
		w.PutInt64(s.L0ItemCount)
		w.PutInt64(s.ColdItemCount)
		w.PutInt64(s.PendingFinalizeCount)
		w.PutInt64(s.AllocatedHotChunks)
		w.PutInt64(s.AllocatedHotBytes)
		w.PutInt64(int64(s.AdaptiveKHot))
		w.PutInt64(s.OverlayBytes)
		w.PutUint64(s.CommittedLSN)
		w.PutUint64(s.PersistedCommitLSN)
		w.PutUint64(s.AppliedLSN)
		w.PutUint64(s.CheckpointLSN)
		w.PutInt64(s.CanceledGroups)
		w.PutInt64(s.CanceledItems)
		w.PutInt64(s.CanceledPointers)
		w.PutInt64(s.BulkCancelRules)
		w.PutInt64(s.ScavengeDropped)
	}
	return w.Buf, nil
}

func DecodeQueueStatsResp(b []byte) (QueueStatsResp, error) {
	r := NewBinReader(b)
	var resp QueueStatsResp
	var err error
	if resp.Err, err = r.GetWireError(); err != nil {
		return resp, err
	}
	if resp.Err.Code == WireErrNone {
		s := &resp.Stats
		if s.BacklogSize, err = r.GetInt64(); err != nil {
			return resp, err
		}
		if s.InProgCount, err = r.GetInt64(); err != nil {
			return resp, err
		}
		if s.ReadyPointerCount, err = r.GetInt64(); err != nil {
			return resp, err
		}
		if s.ParkedPointerCount, err = r.GetInt64(); err != nil {
			return resp, err
		}
		if s.HotItemCount, err = r.GetInt64(); err != nil {
			return resp, err
		}
		if s.L0ItemCount, err = r.GetInt64(); err != nil {
			return resp, err
		}
		if s.ColdItemCount, err = r.GetInt64(); err != nil {
			return resp, err
		}
		if s.PendingFinalizeCount, err = r.GetInt64(); err != nil {
			return resp, err
		}
		if s.AllocatedHotChunks, err = r.GetInt64(); err != nil {
			return resp, err
		}
		if s.AllocatedHotBytes, err = r.GetInt64(); err != nil {
			return resp, err
		}
		ak, err := r.GetInt64()
		if err != nil {
			return resp, err
		}
		s.AdaptiveKHot = int(ak)
		if s.OverlayBytes, err = r.GetInt64(); err != nil {
			return resp, err
		}
		if s.CommittedLSN, err = r.GetUint64(); err != nil {
			return resp, err
		}
		if s.PersistedCommitLSN, err = r.GetUint64(); err != nil {
			return resp, err
		}
		if s.AppliedLSN, err = r.GetUint64(); err != nil {
			return resp, err
		}
		if s.CheckpointLSN, err = r.GetUint64(); err != nil {
			return resp, err
		}
		if s.CanceledGroups, err = r.GetInt64(); err != nil {
			return resp, err
		}
		if s.CanceledItems, err = r.GetInt64(); err != nil {
			return resp, err
		}
		if s.CanceledPointers, err = r.GetInt64(); err != nil {
			return resp, err
		}
		if s.BulkCancelRules, err = r.GetInt64(); err != nil {
			return resp, err
		}
		if s.ScavengeDropped, err = r.GetInt64(); err != nil {
			return resp, err
		}
	}
	if err := r.CheckDone(); err != nil {
		return resp, err
	}
	return resp, nil
}

// --- QueueGroupSketches ---

func EncodeQueueGroupSketchesReq(req QueueGroupSketchesReq) ([]byte, error) {
	return AppendQueueGroupSketchesReq(nil, req)
}

func AppendQueueGroupSketchesReq(dst []byte, req QueueGroupSketchesReq) ([]byte, error) {
	w := newBinWriterInto(dst, QueueClientHeaderSize+16)
	w.putQueueClientHeader(req.Header)
	w.putBytes16(req.GroupScope)
	return w.Buf, nil
}

func DecodeQueueGroupSketchesReq(b []byte) (QueueGroupSketchesReq, error) {
	r := NewBinReader(b)
	var req QueueGroupSketchesReq
	var err error
	if req.Header, err = r.getQueueClientHeader(); err != nil {
		return req, err
	}
	if req.GroupScope, err = r.getBytes16(); err != nil {
		return req, err
	}
	if err := r.CheckDone(); err != nil {
		return req, err
	}
	return req, nil
}

func EncodeQueueGroupSketchesResp(resp QueueGroupSketchesResp) ([]byte, error) {
	if resp.Err.Code != WireErrNone {
		w := NewBinWriter(WireErrHint(resp.Err))
		w.PutWireError(resp.Err)
		return w.Buf, nil
	}
	if !resp.Found {
		w := NewBinWriter(WireErrHint(resp.Err) + 1)
		w.PutWireError(resp.Err)
		w.PutBool(false)
		return w.Buf, nil
	}
	tkSize, err := topKeySliceWireSize(resp.Snapshot.TopKeys)
	if err != nil {
		return nil, err
	}
	hint := WireErrHint(resp.Err) + 1 + 16 + 2*stqueue.HLLRegisters + 8 + tkSize + 8 + stqueue.DepthHistBins*8 + 8
	w := NewBinWriter(hint)
	w.PutWireError(resp.Err)
	w.PutBool(true)
	w.putBytes16(resp.Snapshot.GroupScope)
	w.putHLLRegs(&resp.Snapshot.HLLCur)
	w.putHLLRegs(&resp.Snapshot.HLLPrev)
	w.putFloat64(resp.Snapshot.EstimatedUniqueKeys)
	w.putTopKeySlice(resp.Snapshot.TopKeys)
	w.PutUint64(resp.Snapshot.TotalObserved)
	for i := range stqueue.DepthHistBins {
		w.PutUint64(resp.Snapshot.DepthHistogram[i])
	}
	w.PutInt64(resp.Snapshot.BacklogSize)
	return w.Buf, nil
}

func DecodeQueueGroupSketchesResp(b []byte) (QueueGroupSketchesResp, error) {
	r := NewBinReader(b)
	var resp QueueGroupSketchesResp
	var err error
	if resp.Err, err = r.GetWireError(); err != nil {
		return resp, err
	}
	if resp.Err.Code == WireErrNone {
		if resp.Found, err = r.GetBool(); err != nil {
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
			if resp.Snapshot.TotalObserved, err = r.GetUint64(); err != nil {
				return resp, err
			}
			for i := range stqueue.DepthHistBins {
				if resp.Snapshot.DepthHistogram[i], err = r.GetUint64(); err != nil {
					return resp, err
				}
			}
			if resp.Snapshot.BacklogSize, err = r.GetInt64(); err != nil {
				return resp, err
			}
		}
	}
	if err := r.CheckDone(); err != nil {
		return resp, err
	}
	return resp, nil
}

// --- QueueTelemetrySnapshot ---

func EncodeQueueTelemetrySnapshotReq(req QueueTelemetrySnapshotReq) ([]byte, error) {
	return AppendQueueTelemetrySnapshotReq(nil, req)
}

func AppendQueueTelemetrySnapshotReq(dst []byte, req QueueTelemetrySnapshotReq) ([]byte, error) {
	hint := QueueClientHeaderSize + 8 + 8 + 1 + 1 + 1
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
	w.PutInt64(req.NowMS)
	w.PutInt64(int64(req.Opts.TopN))
	w.putOptBytes16(req.Opts.FilterAccount)
	w.putOptScopePath(req.Opts.FilterScope)
	w.PutUint8(req.Opts.FilterLevel)
	if req.Opts.IncludeLatency {
		w.PutExtField(queueLatencyTag, nil)
	}
	return w.Buf, nil
}

func DecodeQueueTelemetrySnapshotReq(b []byte) (QueueTelemetrySnapshotReq, error) {
	r := NewBinReader(b)
	var req QueueTelemetrySnapshotReq
	var err error
	if req.Header, err = r.getQueueClientHeader(); err != nil {
		return req, err
	}
	if req.NowMS, err = r.GetInt64(); err != nil {
		return req, err
	}
	topN, err := r.GetInt64()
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
	if req.Opts.FilterLevel, err = r.GetUint8(); err != nil {
		return req, err
	}
	if _, req.Opts.IncludeLatency, err = r.queueLatencyExtension(); err != nil {
		return req, err
	}
	if err := r.CheckDone(); err != nil {
		return req, err
	}
	return req, nil
}

func EncodeQueueTelemetrySnapshotResp(resp QueueTelemetrySnapshotResp) ([]byte, error) {
	return EncodeQueueTelemetrySnapshotRespWithLatency(resp, len(resp.Snapshot.Latency) != 0 || resp.Snapshot.LatencyPartial)
}

func EncodeQueueTelemetrySnapshotRespWithLatency(resp QueueTelemetrySnapshotResp, includeLatency bool) ([]byte, error) {
	if resp.Err.Code != WireErrNone {
		w := NewBinWriter(WireErrHint(resp.Err))
		w.PutWireError(resp.Err)
		return w.Buf, nil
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
	hint := WireErrHint(resp.Err) + 8 + stqueue.HLLRegisters + 8*5 + 5*16*8 + 10*4 +
		len(s.TopAccounts)*QueueAccountTrafficWireSize +
		len(s.TopEnvs)*QueueEnvTrafficWireSize +
		len(s.TopFunctions)*QueueFunctionTrafficWireSize +
		len(s.TopHotKeys)*QueueHotKeyTrafficWireSize +
		(len(s.EnvLittlesLaw)+len(s.FunctionLittlesLaw))*QueueLittlesLawWireSize
	if includeLatency {
		if len(s.Latency) > MaxQueueBulkResponseBytes/QueueScopeLatencyWireSize {
			return nil, fmt.Errorf("%w: too many queue latency scopes", ErrInvalidMessage)
		}
		hint += QueueLatencyHeaderWireSize + len(s.Latency)*QueueScopeLatencyWireSize
	}
	for i := range s.TopDeadClients {
		if uint64(len(s.TopDeadClients[i].ClientID)) > math.MaxUint32 {
			return nil, fmt.Errorf("%w: client traffic ClientID exceeds uint32", ErrInvalidMessage)
		}
		hint += QueueClientTrafficMinWireSize + len(s.TopDeadClients[i].ClientID)
	}
	for _, list := range [][]stqueue.BucketRankingEntry{s.TopBucketsByDepth, s.TopBucketsByCardinality, s.TopBucketsByBurndown} {
		for i := range list {
			sz, err := BucketRankingEntryWireSize(&list[i])
			if err != nil {
				return nil, err
			}
			hint += sz
		}
	}

	w := NewBinWriter(hint)
	w.PutWireError(resp.Err)
	w.putFloat64(s.WindowSeconds)
	w.putHLLRegs(&s.HLLRegs)
	w.PutUint64(s.RollingUniqueKeys)
	w.PutInt64(s.BacklogSize)
	w.PutInt64(s.InProgCount)
	w.PutInt64(s.TotalWIP)
	for i := range 16 {
		w.PutInt64(s.BucketDepthBins[i])
	}
	for i := range 16 {
		w.PutInt64(s.KeysPerFunctionBins[i])
	}
	w.PutInt64(s.MaxFunctionKeys)
	for i := range 16 {
		w.PutInt64(s.SystemLatencyBinsMS[i])
	}
	for i := range 16 {
		w.PutInt64(s.SojournLatencyBinsMS[i])
	}
	for i := range 16 {
		w.PutInt64(s.ExecDurationBinsMS[i])
	}

	w.PutUint32(uint32(len(s.TopAccounts)))
	for i := range s.TopAccounts {
		e := &s.TopAccounts[i]
		w.putBytes16(e.AccountID)
		w.PutInt64(e.Enqueues)
		w.PutInt64(e.Claims)
		w.PutInt64(e.Acks)
		w.PutInt64(e.Scavenges)
		w.PutInt64(e.Parks)
		w.PutInt64(e.EstOps)
		w.PutInt64(e.EstOpsError)
		w.PutInt64(e.Samples)
		w.putFloat64(e.EstEnqueueRPS)
		w.putFloat64(e.EstClaimRPS)
		w.putFloat64(e.EstAckRPS)
		w.putFloat64(e.EstScavengeRPS)
		w.putFloat64(e.EstParkRPS)
	}
	w.PutUint32(uint32(len(s.TopEnvs)))
	for i := range s.TopEnvs {
		e := &s.TopEnvs[i]
		w.putBytes16(e.AccountID)
		w.putBytes16(e.EnvID)
		w.PutInt64(e.Enqueues)
		w.PutInt64(e.Claims)
		w.PutInt64(e.Acks)
		w.PutInt64(e.Scavenges)
		w.PutInt64(e.Parks)
		w.PutInt64(e.EstOps)
		w.PutInt64(e.EstOpsError)
		w.PutInt64(e.Samples)
		w.putFloat64(e.EstEnqueueRPS)
		w.putFloat64(e.EstClaimRPS)
		w.putFloat64(e.EstAckRPS)
		w.putFloat64(e.EstScavengeRPS)
		w.putFloat64(e.EstParkRPS)
	}
	w.PutUint32(uint32(len(s.TopFunctions)))
	for i := range s.TopFunctions {
		e := &s.TopFunctions[i]
		w.putScopePath(e.Scope)
		w.PutInt64(e.Enqueues)
		w.PutInt64(e.Claims)
		w.PutInt64(e.Acks)
		w.PutInt64(e.Scavenges)
		w.PutInt64(e.Parks)
		w.PutInt64(e.EstOps)
		w.PutInt64(e.EstOpsError)
		w.PutInt64(e.Samples)
		w.putFloat64(e.EstEnqueueRPS)
		w.putFloat64(e.EstClaimRPS)
		w.putFloat64(e.EstAckRPS)
		w.putFloat64(e.EstScavengeRPS)
		w.putFloat64(e.EstParkRPS)
	}
	w.PutUint32(uint32(len(s.TopHotKeys)))
	for i := range s.TopHotKeys {
		e := &s.TopHotKeys[i]
		w.putPointerKey(e.Pointer)
		w.PutInt64(e.Enqueues)
		w.PutInt64(e.Claims)
		w.PutInt64(e.Acks)
		w.PutInt64(e.Scavenges)
		w.PutInt64(e.Parks)
		w.PutInt64(e.EstOps)
		w.PutInt64(e.EstOpsError)
		w.PutInt64(e.Samples)
		w.putFloat64(e.EstEnqueueRPS)
		w.putFloat64(e.EstClaimRPS)
		w.putFloat64(e.EstAckRPS)
		w.putFloat64(e.EstScavengeRPS)
		w.putFloat64(e.EstParkRPS)
	}
	w.PutUint32(uint32(len(s.TopDeadClients)))
	for i := range s.TopDeadClients {
		e := &s.TopDeadClients[i]
		w.PutString(e.ClientID)
		w.PutInt64(e.ConfirmedDeaths)
		w.PutInt64(e.ProvisionalDeaths)
		w.PutInt64(e.StaleTokenRejects)
		w.PutInt64(e.EstOps)
		w.PutInt64(e.EstOpsError)
		w.PutInt64(e.Samples)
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
		w.PutUint8(queueLatencyTag)
		w.PutExtension(func(w *BinWriter) {
			w.PutBool(s.LatencyPartial)
			w.PutUint32(uint32(len(s.Latency)))
			for i := range s.Latency {
				e := &s.Latency[i]
				w.putScopePath(e.Scope)
				w.PutUint8(e.Level)
				for _, h := range []*latency.Histogram{&e.SystemWait, &e.SojournWait, &e.QueueWait, &e.Execution} {
					for _, n := range h.Bins {
						w.PutUint32(n)
					}
					w.PutUint64(h.Count)
					w.PutUint64(h.SumUS)
					w.PutUint64(h.MaxUS)
				}
				w.PutInt64(e.OldestEligibleAgeMS)
			}
		})
	}
	return w.Buf, nil
}

func DecodeQueueTelemetrySnapshotResp(b []byte) (QueueTelemetrySnapshotResp, error) {
	return DecodeQueueTelemetrySnapshotRespWithLatency(b, false)
}

func DecodeQueueTelemetrySnapshotRespWithLatency(b []byte, expectLatency bool) (QueueTelemetrySnapshotResp, error) {
	r := NewBinReader(b)
	var resp QueueTelemetrySnapshotResp
	var err error
	if resp.Err, err = r.GetWireError(); err != nil {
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
		if s.RollingUniqueKeys, err = r.GetUint64(); err != nil {
			return resp, err
		}
		if s.BacklogSize, err = r.GetInt64(); err != nil {
			return resp, err
		}
		if s.InProgCount, err = r.GetInt64(); err != nil {
			return resp, err
		}
		if s.TotalWIP, err = r.GetInt64(); err != nil {
			return resp, err
		}
		for i := range 16 {
			if s.BucketDepthBins[i], err = r.GetInt64(); err != nil {
				return resp, err
			}
		}
		for i := range 16 {
			if s.KeysPerFunctionBins[i], err = r.GetInt64(); err != nil {
				return resp, err
			}
		}
		if s.MaxFunctionKeys, err = r.GetInt64(); err != nil {
			return resp, err
		}
		for i := range 16 {
			if s.SystemLatencyBinsMS[i], err = r.GetInt64(); err != nil {
				return resp, err
			}
		}
		for i := range 16 {
			if s.SojournLatencyBinsMS[i], err = r.GetInt64(); err != nil {
				return resp, err
			}
		}
		for i := range 16 {
			if s.ExecDurationBinsMS[i], err = r.GetInt64(); err != nil {
				return resp, err
			}
		}

		n, err := r.GetUint32()
		if err != nil {
			return resp, err
		}
		if uint64(n) > uint64(r.Remaining()/QueueAccountTrafficWireSize) || n > math.MaxInt32 {
			return resp, fmt.Errorf("%w: implausible top accounts count %d", ErrInvalidMessage, n)
		}
		if n > 0 {
			s.TopAccounts = make([]stqueue.AccountTrafficEntry, n)
			for i := range n {
				e := &s.TopAccounts[i]
				if e.AccountID, err = r.getBytes16(); err != nil {
					return resp, err
				}
				if e.Enqueues, err = r.GetInt64(); err != nil {
					return resp, err
				}
				if e.Claims, err = r.GetInt64(); err != nil {
					return resp, err
				}
				if e.Acks, err = r.GetInt64(); err != nil {
					return resp, err
				}
				if e.Scavenges, err = r.GetInt64(); err != nil {
					return resp, err
				}
				if e.Parks, err = r.GetInt64(); err != nil {
					return resp, err
				}
				if e.EstOps, err = r.GetInt64(); err != nil {
					return resp, err
				}
				if e.EstOpsError, err = r.GetInt64(); err != nil {
					return resp, err
				}
				if e.Samples, err = r.GetInt64(); err != nil {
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

		if n, err = r.GetUint32(); err != nil {
			return resp, err
		}
		if uint64(n) > uint64(r.Remaining()/QueueEnvTrafficWireSize) || n > math.MaxInt32 {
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
				if e.Enqueues, err = r.GetInt64(); err != nil {
					return resp, err
				}
				if e.Claims, err = r.GetInt64(); err != nil {
					return resp, err
				}
				if e.Acks, err = r.GetInt64(); err != nil {
					return resp, err
				}
				if e.Scavenges, err = r.GetInt64(); err != nil {
					return resp, err
				}
				if e.Parks, err = r.GetInt64(); err != nil {
					return resp, err
				}
				if e.EstOps, err = r.GetInt64(); err != nil {
					return resp, err
				}
				if e.EstOpsError, err = r.GetInt64(); err != nil {
					return resp, err
				}
				if e.Samples, err = r.GetInt64(); err != nil {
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

		if n, err = r.GetUint32(); err != nil {
			return resp, err
		}
		if uint64(n) > uint64(r.Remaining()/QueueFunctionTrafficWireSize) || n > math.MaxInt32 {
			return resp, fmt.Errorf("%w: implausible top functions count %d", ErrInvalidMessage, n)
		}
		if n > 0 {
			s.TopFunctions = make([]stqueue.FunctionTrafficEntry, n)
			for i := range n {
				e := &s.TopFunctions[i]
				if e.Scope, err = r.getScopePath(); err != nil {
					return resp, err
				}
				if e.Enqueues, err = r.GetInt64(); err != nil {
					return resp, err
				}
				if e.Claims, err = r.GetInt64(); err != nil {
					return resp, err
				}
				if e.Acks, err = r.GetInt64(); err != nil {
					return resp, err
				}
				if e.Scavenges, err = r.GetInt64(); err != nil {
					return resp, err
				}
				if e.Parks, err = r.GetInt64(); err != nil {
					return resp, err
				}
				if e.EstOps, err = r.GetInt64(); err != nil {
					return resp, err
				}
				if e.EstOpsError, err = r.GetInt64(); err != nil {
					return resp, err
				}
				if e.Samples, err = r.GetInt64(); err != nil {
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

		if n, err = r.GetUint32(); err != nil {
			return resp, err
		}
		if uint64(n) > uint64(r.Remaining()/QueueHotKeyTrafficWireSize) || n > math.MaxInt32 {
			return resp, fmt.Errorf("%w: implausible top hot keys count %d", ErrInvalidMessage, n)
		}
		if n > 0 {
			s.TopHotKeys = make([]stqueue.HotKeyEntry, n)
			for i := range n {
				e := &s.TopHotKeys[i]
				if e.Pointer, err = r.getPointerKey(); err != nil {
					return resp, err
				}
				if e.Enqueues, err = r.GetInt64(); err != nil {
					return resp, err
				}
				if e.Claims, err = r.GetInt64(); err != nil {
					return resp, err
				}
				if e.Acks, err = r.GetInt64(); err != nil {
					return resp, err
				}
				if e.Scavenges, err = r.GetInt64(); err != nil {
					return resp, err
				}
				if e.Parks, err = r.GetInt64(); err != nil {
					return resp, err
				}
				if e.EstOps, err = r.GetInt64(); err != nil {
					return resp, err
				}
				if e.EstOpsError, err = r.GetInt64(); err != nil {
					return resp, err
				}
				if e.Samples, err = r.GetInt64(); err != nil {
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

		if n, err = r.GetUint32(); err != nil {
			return resp, err
		}
		if uint64(n) > uint64(r.Remaining()/QueueClientTrafficMinWireSize) || n > math.MaxInt32 {
			return resp, fmt.Errorf("%w: implausible top dead clients count %d", ErrInvalidMessage, n)
		}
		if n > 0 {
			s.TopDeadClients = make([]stqueue.ClientTrafficEntry, n)
			for i := range n {
				e := &s.TopDeadClients[i]
				if e.ClientID, err = r.GetString(); err != nil {
					return resp, err
				}
				if e.ConfirmedDeaths, err = r.GetInt64(); err != nil {
					return resp, err
				}
				if e.ProvisionalDeaths, err = r.GetInt64(); err != nil {
					return resp, err
				}
				if e.StaleTokenRejects, err = r.GetInt64(); err != nil {
					return resp, err
				}
				if e.EstOps, err = r.GetInt64(); err != nil {
					return resp, err
				}
				if e.EstOpsError, err = r.GetInt64(); err != nil {
					return resp, err
				}
				if e.Samples, err = r.GetInt64(); err != nil {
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
	if err := r.CheckDone(); err != nil {
		return resp, err
	}
	return resp, nil
}

func (r *BinReader) queueLatencyExtension() (BinReader, bool, error) {
	if r.Remaining() == 0 || r.B[r.Off] != queueLatencyTag {
		return BinReader{}, false, nil
	}
	r.Off++
	if r.Remaining() == 0 {
		return BinReader{}, false, fmt.Errorf("%w: truncated queue latency extension", ErrInvalidMessage)
	}
	return r.ReadExtension()
}

func (r *BinReader) readQueueLatency(s *stqueue.TopKSnapshot) error {
	var err error
	if s.LatencyPartial, err = r.GetBool(); err != nil {
		return err
	}
	n, err := r.GetUint32()
	if err != nil {
		return err
	}
	if uint64(n) > uint64(min(r.Remaining(), MaxQueueBulkResponseBytes)/QueueScopeLatencyWireSize) {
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
		if e.Level, err = r.GetUint8(); err != nil {
			return err
		}
		for _, h := range []*latency.Histogram{&e.SystemWait, &e.SojournWait, &e.QueueWait, &e.Execution} {
			for j := range h.Bins {
				if h.Bins[j], err = r.GetUint32(); err != nil {
					return err
				}
			}
			if h.Count, err = r.GetUint64(); err != nil {
				return err
			}
			if h.SumUS, err = r.GetUint64(); err != nil {
				return err
			}
			if h.MaxUS, err = r.GetUint64(); err != nil {
				return err
			}
		}
		if e.OldestEligibleAgeMS, err = r.GetInt64(); err != nil {
			return err
		}
	}
	return r.CheckDone()
}

// --- QueueClientDeathStats ---

func EncodeQueueClientDeathStatsReq(req QueueClientDeathStatsReq) ([]byte, error) {
	return AppendQueueClientDeathStatsReq(nil, req)
}

func AppendQueueClientDeathStatsReq(dst []byte, req QueueClientDeathStatsReq) ([]byte, error) {
	w := newBinWriterInto(dst, QueueClientHeaderSize)
	w.putQueueClientHeader(req.Header)
	return w.Buf, nil
}

func DecodeQueueClientDeathStatsReq(b []byte) (QueueClientDeathStatsReq, error) {
	r := NewBinReader(b)
	var req QueueClientDeathStatsReq
	var err error
	if req.Header, err = r.getQueueClientHeader(); err != nil {
		return req, err
	}
	if err := r.CheckDone(); err != nil {
		return req, err
	}
	return req, nil
}

func EncodeQueueClientDeathStatsResp(resp QueueClientDeathStatsResp) ([]byte, error) {
	if resp.Err.Code != WireErrNone {
		w := NewBinWriter(WireErrHint(resp.Err))
		w.PutWireError(resp.Err)
		return w.Buf, nil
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
	hint := WireErrHint(resp.Err) + dSize + pSize + zSize + 4
	for i := range s.Clients {
		if uint64(len(s.Clients[i].ClientID)) > math.MaxUint32 {
			return nil, fmt.Errorf("%w: client death ClientID exceeds uint32", ErrInvalidMessage)
		}
		hint += QueueClientDeathEntryMinWireSize + len(s.Clients[i].ClientID)
	}
	w := NewBinWriter(hint)
	w.PutWireError(resp.Err)
	w.putTopKeySlice(s.TopDeadClients)
	w.putTopKeySlice(s.TopProvisionalDeathClients)
	w.putTopKeySlice(s.TopZombieClients)
	w.PutUint32(uint32(len(s.Clients)))
	for i := range s.Clients {
		c := &s.Clients[i]
		w.PutString(c.ClientID)
		w.PutUint64(c.ConfirmedDeaths)
		w.PutUint64(c.ProvisionalDeaths)
		w.PutUint64(c.StaleTokenRejects)
		w.PutInt64(c.ActiveLeases)
		w.PutInt64(c.LastDeathAtMS)
	}
	return w.Buf, nil
}

func DecodeQueueClientDeathStatsResp(b []byte) (QueueClientDeathStatsResp, error) {
	r := NewBinReader(b)
	var resp QueueClientDeathStatsResp
	var err error
	if resp.Err, err = r.GetWireError(); err != nil {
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
		n, err := r.GetUint32()
		if err != nil {
			return resp, err
		}
		if uint64(n) > uint64(r.Remaining()/QueueClientDeathEntryMinWireSize) || n > math.MaxInt32 {
			return resp, fmt.Errorf("%w: implausible client death entry count %d", ErrInvalidMessage, n)
		}
		if n > 0 {
			s.Clients = make([]stqueue.ClientDeathEntry, n)
			for i := range n {
				c := &s.Clients[i]
				if c.ClientID, err = r.GetString(); err != nil {
					return resp, err
				}
				if c.ConfirmedDeaths, err = r.GetUint64(); err != nil {
					return resp, err
				}
				if c.ProvisionalDeaths, err = r.GetUint64(); err != nil {
					return resp, err
				}
				if c.StaleTokenRejects, err = r.GetUint64(); err != nil {
					return resp, err
				}
				if c.ActiveLeases, err = r.GetInt64(); err != nil {
					return resp, err
				}
				if c.LastDeathAtMS, err = r.GetInt64(); err != nil {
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

// --- QueueInspectBucket ---

func EncodeQueueInspectBucketReq(req QueueInspectBucketReq) ([]byte, error) {
	return AppendQueueInspectBucketReq(nil, req)
}

func AppendQueueInspectBucketReq(dst []byte, req QueueInspectBucketReq) ([]byte, error) {
	w := newBinWriterInto(dst, QueueClientHeaderSize+QueuePointerKeyWireSize)
	w.putQueueClientHeader(req.Header)
	w.putPointerKey(req.Pointer)
	return w.Buf, nil
}

func DecodeQueueInspectBucketReq(b []byte) (QueueInspectBucketReq, error) {
	r := NewBinReader(b)
	var req QueueInspectBucketReq
	var err error
	if req.Header, err = r.getQueueClientHeader(); err != nil {
		return req, err
	}
	if req.Pointer, err = r.getPointerKey(); err != nil {
		return req, err
	}
	if err := r.CheckDone(); err != nil {
		return req, err
	}
	return req, nil
}

func EncodeQueueInspectBucketResp(resp QueueInspectBucketResp) ([]byte, error) {
	if resp.Err.Code != WireErrNone {
		w := NewBinWriter(WireErrHint(resp.Err))
		w.PutWireError(resp.Err)
		return w.Buf, nil
	}
	if !resp.Found {
		w := NewBinWriter(WireErrHint(resp.Err) + 1)
		w.PutWireError(resp.Err)
		w.PutBool(false)
		return w.Buf, nil
	}
	brSize, err := BucketRankingEntryWireSize(&resp.Inspection.BucketRankingEntry)
	if err != nil {
		return nil, err
	}
	w := NewBinWriter(WireErrHint(resp.Err) + 1 + brSize + 2 + 1)
	w.PutWireError(resp.Err)
	w.PutBool(true)
	w.putBucketInspection(resp.Inspection)
	return w.Buf, nil
}

func DecodeQueueInspectBucketResp(b []byte) (QueueInspectBucketResp, error) {
	r := NewBinReader(b)
	var resp QueueInspectBucketResp
	var err error
	if resp.Err, err = r.GetWireError(); err != nil {
		return resp, err
	}
	if resp.Err.Code == WireErrNone {
		if resp.Found, err = r.GetBool(); err != nil {
			return resp, err
		}
		if resp.Found {
			if resp.Inspection, err = r.getBucketInspection(); err != nil {
				return resp, err
			}
		}
	}
	if err := r.CheckDone(); err != nil {
		return resp, err
	}
	return resp, nil
}

// --- QueueInspectItem ---

func EncodeQueueInspectItemReq(req QueueInspectItemReq) ([]byte, error) {
	return AppendQueueInspectItemReq(nil, req)
}

func AppendQueueInspectItemReq(dst []byte, req QueueInspectItemReq) ([]byte, error) {
	hint := QueueClientHeaderSize + QueueItemKeyWireSize + 1 + 16
	if req.Req.Pointer != nil {
		hint += QueuePointerKeyWireSize
	}
	w := newBinWriterInto(dst, hint)
	w.putQueueClientHeader(req.Header)
	w.putItemKey(req.Req.ItemIDHash)
	w.putOptPointerKey(req.Req.Pointer)
	w.putBytes16(req.Req.GroupScope)
	return w.Buf, nil
}

func DecodeQueueInspectItemReq(b []byte) (QueueInspectItemReq, error) {
	r := NewBinReader(b)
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
	if err := r.CheckDone(); err != nil {
		return req, err
	}
	return req, nil
}

func EncodeQueueInspectItemResp(resp QueueInspectItemResp) ([]byte, error) {
	if resp.Err.Code != WireErrNone {
		w := NewBinWriter(WireErrHint(resp.Err))
		w.PutWireError(resp.Err)
		return w.Buf, nil
	}
	ins := &resp.Inspection
	if err := validateStoredItemFields(&ins.Item); err != nil {
		return nil, err
	}
	brSize, err := BucketRankingEntryWireSize(&ins.Bucket.BucketRankingEntry)
	if err != nil {
		return nil, err
	}
	if uint64(len(ins.ETASource)) > math.MaxUint32 {
		return nil, fmt.Errorf("%w: inspect item ETASource exceeds uint32", ErrInvalidMessage)
	}
	hint := WireErrHint(resp.Err) + QueueStoredItemWireSize(&ins.Item) + brSize + 3 + 8 + 1 + 8 + 8*3 + 1 + 4 + len(ins.ETASource)
	w := NewBinWriter(hint)
	w.PutWireError(resp.Err)
	w.putStoredItem(ins.Item)
	w.putBucketInspection(ins.Bucket)
	w.PutInt64(ins.Position)
	w.PutBool(ins.PositionExact)
	w.PutInt64(ins.ScheduledWaitMS)
	w.putFloat64(ins.EstQueueWaitSec)
	w.putFloat64(ins.EstStartETASec)
	w.putFloat64(ins.EstFinishETASec)
	w.PutBool(ins.ETAKnown)
	w.PutString(ins.ETASource)
	return w.Buf, nil
}

func DecodeQueueInspectItemResp(b []byte) (QueueInspectItemResp, error) {
	r := NewBinReader(b)
	var resp QueueInspectItemResp
	var err error
	if resp.Err, err = r.GetWireError(); err != nil {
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
		if ins.Position, err = r.GetInt64(); err != nil {
			return resp, err
		}
		if ins.PositionExact, err = r.GetBool(); err != nil {
			return resp, err
		}
		if ins.ScheduledWaitMS, err = r.GetInt64(); err != nil {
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
		if ins.ETAKnown, err = r.GetBool(); err != nil {
			return resp, err
		}
		if ins.ETASource, err = r.GetString(); err != nil {
			return resp, err
		}
	}
	if err := r.CheckDone(); err != nil {
		return resp, err
	}
	return resp, nil
}

// --- QueueSetScopePriority ---

func EncodeQueueSetScopePriorityReq(req QueueSetScopePriorityReq) ([]byte, error) {
	return AppendQueueSetScopePriorityReq(nil, req)
}

func AppendQueueSetScopePriorityReq(dst []byte, req QueueSetScopePriorityReq) ([]byte, error) {
	w := newBinWriterInto(dst, QueueClientHeaderSize+1+16+QueuePointerKeyWireSize+2+8+1)
	w.putQueueClientHeader(req.Header)
	w.PutUint8(req.Req.Level)
	w.putBytes16(req.Req.ScopeID)
	w.putPointerKey(req.Req.Pointer)
	w.PutUint16(req.Req.Priority)
	w.PutUint64(req.Req.Version)
	w.PutBool(req.Req.Explicit)
	return w.Buf, nil
}

func DecodeQueueSetScopePriorityReq(b []byte) (QueueSetScopePriorityReq, error) {
	r := NewBinReader(b)
	var req QueueSetScopePriorityReq
	var err error
	if req.Header, err = r.getQueueClientHeader(); err != nil {
		return req, err
	}
	if req.Req.Level, err = r.GetUint8(); err != nil {
		return req, err
	}
	if req.Req.ScopeID, err = r.getBytes16(); err != nil {
		return req, err
	}
	if req.Req.Pointer, err = r.getPointerKey(); err != nil {
		return req, err
	}
	if req.Req.Priority, err = r.GetUint16(); err != nil {
		return req, err
	}
	if req.Req.Version, err = r.GetUint64(); err != nil {
		return req, err
	}
	if req.Req.Explicit, err = r.GetBool(); err != nil {
		return req, err
	}
	if err := r.CheckDone(); err != nil {
		return req, err
	}
	return req, nil
}

func EncodeQueueSetScopePriorityResp(resp QueueSetScopePriorityResp) ([]byte, error) {
	w := NewBinWriter(WireErrHint(resp.Err))
	w.PutWireError(resp.Err)
	return w.Buf, nil
}

func DecodeQueueSetScopePriorityResp(b []byte) (QueueSetScopePriorityResp, error) {
	r := NewBinReader(b)
	var resp QueueSetScopePriorityResp
	var err error
	if resp.Err, err = r.GetWireError(); err != nil {
		return resp, err
	}
	if err := r.CheckDone(); err != nil {
		return resp, err
	}
	return resp, nil
}

// --- QueuePauseScope ---

func EncodeQueuePauseScopeReq(req QueuePauseScopeReq) ([]byte, error) {
	return AppendQueuePauseScopeReq(nil, req)
}

func AppendQueuePauseScopeReq(dst []byte, req QueuePauseScopeReq) ([]byte, error) {
	w := newBinWriterInto(dst, QueueClientHeaderSize+1+16+8)
	w.putQueueClientHeader(req.Header)
	w.PutUint8(req.Req.Level)
	w.putBytes16(req.Req.ScopeID)
	w.PutUint64(req.Req.Version)
	return w.Buf, nil
}

func DecodeQueuePauseScopeReq(b []byte) (QueuePauseScopeReq, error) {
	r := NewBinReader(b)
	var req QueuePauseScopeReq
	var err error
	if req.Header, err = r.getQueueClientHeader(); err != nil {
		return req, err
	}
	if req.Req.Level, err = r.GetUint8(); err != nil {
		return req, err
	}
	if req.Req.ScopeID, err = r.getBytes16(); err != nil {
		return req, err
	}
	if req.Req.Version, err = r.GetUint64(); err != nil {
		return req, err
	}
	if err := r.CheckDone(); err != nil {
		return req, err
	}
	return req, nil
}

func EncodeQueuePauseScopeResp(resp QueuePauseScopeResp) ([]byte, error) {
	w := NewBinWriter(WireErrHint(resp.Err))
	w.PutWireError(resp.Err)
	return w.Buf, nil
}

func DecodeQueuePauseScopeResp(b []byte) (QueuePauseScopeResp, error) {
	r := NewBinReader(b)
	var resp QueuePauseScopeResp
	var err error
	if resp.Err, err = r.GetWireError(); err != nil {
		return resp, err
	}
	if err := r.CheckDone(); err != nil {
		return resp, err
	}
	return resp, nil
}

// --- QueueUnpauseScope ---

func EncodeQueueUnpauseScopeReq(req QueueUnpauseScopeReq) ([]byte, error) {
	return AppendQueueUnpauseScopeReq(nil, req)
}

func AppendQueueUnpauseScopeReq(dst []byte, req QueueUnpauseScopeReq) ([]byte, error) {
	w := newBinWriterInto(dst, QueueClientHeaderSize+1+16+8)
	w.putQueueClientHeader(req.Header)
	w.PutUint8(req.Req.Level)
	w.putBytes16(req.Req.ScopeID)
	w.PutUint64(req.Req.Version)
	return w.Buf, nil
}

func DecodeQueueUnpauseScopeReq(b []byte) (QueueUnpauseScopeReq, error) {
	r := NewBinReader(b)
	var req QueueUnpauseScopeReq
	var err error
	if req.Header, err = r.getQueueClientHeader(); err != nil {
		return req, err
	}
	if req.Req.Level, err = r.GetUint8(); err != nil {
		return req, err
	}
	if req.Req.ScopeID, err = r.getBytes16(); err != nil {
		return req, err
	}
	if req.Req.Version, err = r.GetUint64(); err != nil {
		return req, err
	}
	if err := r.CheckDone(); err != nil {
		return req, err
	}
	return req, nil
}

func EncodeQueueUnpauseScopeResp(resp QueueUnpauseScopeResp) ([]byte, error) {
	w := NewBinWriter(WireErrHint(resp.Err))
	w.PutWireError(resp.Err)
	return w.Buf, nil
}

func DecodeQueueUnpauseScopeResp(b []byte) (QueueUnpauseScopeResp, error) {
	r := NewBinReader(b)
	var resp QueueUnpauseScopeResp
	var err error
	if resp.Err, err = r.GetWireError(); err != nil {
		return resp, err
	}
	if err := r.CheckDone(); err != nil {
		return resp, err
	}
	return resp, nil
}

// --- QueueIsScopePaused ---

func EncodeQueueIsScopePausedReq(req QueueIsScopePausedReq) ([]byte, error) {
	return AppendQueueIsScopePausedReq(nil, req)
}

func AppendQueueIsScopePausedReq(dst []byte, req QueueIsScopePausedReq) ([]byte, error) {
	w := newBinWriterInto(dst, QueueClientHeaderSize+1+16)
	w.putQueueClientHeader(req.Header)
	w.PutUint8(req.Level)
	w.putBytes16(req.ScopeID)
	return w.Buf, nil
}

func DecodeQueueIsScopePausedReq(b []byte) (QueueIsScopePausedReq, error) {
	r := NewBinReader(b)
	var req QueueIsScopePausedReq
	var err error
	if req.Header, err = r.getQueueClientHeader(); err != nil {
		return req, err
	}
	if req.Level, err = r.GetUint8(); err != nil {
		return req, err
	}
	if req.ScopeID, err = r.getBytes16(); err != nil {
		return req, err
	}
	if err := r.CheckDone(); err != nil {
		return req, err
	}
	return req, nil
}

func EncodeQueueIsScopePausedResp(resp QueueIsScopePausedResp) ([]byte, error) {
	hint := WireErrHint(resp.Err)
	if resp.Err.Code == WireErrNone {
		hint++
	}
	w := NewBinWriter(hint)
	w.PutWireError(resp.Err)
	if resp.Err.Code == WireErrNone {
		w.PutBool(resp.Paused)
	}
	return w.Buf, nil
}

func DecodeQueueIsScopePausedResp(b []byte) (QueueIsScopePausedResp, error) {
	r := NewBinReader(b)
	var resp QueueIsScopePausedResp
	var err error
	if resp.Err, err = r.GetWireError(); err != nil {
		return resp, err
	}
	if resp.Err.Code == WireErrNone {
		if resp.Paused, err = r.GetBool(); err != nil {
			return resp, err
		}
	}
	if err := r.CheckDone(); err != nil {
		return resp, err
	}
	return resp, nil
}

// --- QueueGetItem ---

func EncodeQueueGetItemReq(req QueueGetItemReq) ([]byte, error) {
	return AppendQueueGetItemReq(nil, req)
}

func AppendQueueGetItemReq(dst []byte, req QueueGetItemReq) ([]byte, error) {
	hint := QueueClientHeaderSize + QueueItemKeyWireSize + 1 + 16
	if req.Req.Pointer != nil {
		hint += QueuePointerKeyWireSize
	}
	w := newBinWriterInto(dst, hint)
	w.putQueueClientHeader(req.Header)
	w.putItemKey(req.Req.ItemIDHash)
	w.putOptPointerKey(req.Req.Pointer)
	w.putBytes16(req.Req.GroupScope)
	return w.Buf, nil
}

func DecodeQueueGetItemReq(b []byte) (QueueGetItemReq, error) {
	r := NewBinReader(b)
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
	if err := r.CheckDone(); err != nil {
		return req, err
	}
	return req, nil
}

func EncodeQueueGetItemResp(resp QueueGetItemResp) ([]byte, error) {
	if resp.Err.Code != WireErrNone {
		w := NewBinWriter(WireErrHint(resp.Err))
		w.PutWireError(resp.Err)
		return w.Buf, nil
	}
	if err := validateStoredItemFields(&resp.Item); err != nil {
		return nil, err
	}
	w := NewBinWriter(WireErrHint(resp.Err) + QueueStoredItemWireSize(&resp.Item))
	w.PutWireError(resp.Err)
	w.putStoredItem(resp.Item)
	return w.Buf, nil
}

func DecodeQueueGetItemResp(b []byte) (QueueGetItemResp, error) {
	r := NewBinReader(b)
	var resp QueueGetItemResp
	var err error
	if resp.Err, err = r.GetWireError(); err != nil {
		return resp, err
	}
	if resp.Err.Code == WireErrNone {
		if resp.Item, err = r.getStoredItem(); err != nil {
			return resp, err
		}
	}
	if err := r.CheckDone(); err != nil {
		return resp, err
	}
	return resp, nil
}

// --- QueuePeekPointer ---

func EncodeQueuePeekPointerReq(req QueuePeekPointerReq) ([]byte, error) {
	return AppendQueuePeekPointerReq(nil, req)
}

func AppendQueuePeekPointerReq(dst []byte, req QueuePeekPointerReq) ([]byte, error) {
	w := newBinWriterInto(dst, QueueClientHeaderSize+QueuePointerKeyWireSize+24+1+8+QueueItemKeyWireSize)
	w.putQueueClientHeader(req.Header)
	w.putPointerKey(req.Req.Pointer)
	w.PutInt64(req.Req.FromMS)
	w.PutInt64(req.Req.UntilMS)
	w.PutInt64(int64(req.Req.MaxItems))
	w.PutBool(req.Req.HasAfterCursor)
	w.PutInt64(req.Req.AfterAtMS)
	w.putItemKey(req.Req.AfterItemIDHash)
	return w.Buf, nil
}

func DecodeQueuePeekPointerReq(b []byte) (QueuePeekPointerReq, error) {
	r := NewBinReader(b)
	var req QueuePeekPointerReq
	var err error
	if req.Header, err = r.getQueueClientHeader(); err != nil {
		return req, err
	}
	if req.Req.Pointer, err = r.getPointerKey(); err != nil {
		return req, err
	}
	if req.Req.FromMS, err = r.GetInt64(); err != nil {
		return req, err
	}
	if req.Req.UntilMS, err = r.GetInt64(); err != nil {
		return req, err
	}
	maxItems, err := r.GetInt64()
	if err != nil {
		return req, err
	}
	req.Req.MaxItems = int(maxItems)
	if req.Req.HasAfterCursor, err = r.GetBool(); err != nil {
		return req, err
	}
	if req.Req.AfterAtMS, err = r.GetInt64(); err != nil {
		return req, err
	}
	if req.Req.AfterItemIDHash, err = r.getItemKey(); err != nil {
		return req, err
	}
	if err := r.CheckDone(); err != nil {
		return req, err
	}
	return req, nil
}

func EncodeQueuePeekPointerResp(resp QueuePeekPointerResp) ([]byte, error) {
	if resp.Err.Code != WireErrNone {
		w := NewBinWriter(WireErrHint(resp.Err))
		w.PutWireError(resp.Err)
		return w.Buf, nil
	}
	if uint64(len(resp.Items)) > math.MaxUint32 {
		return nil, fmt.Errorf("%w: peek pointer item count %d exceeds uint32", ErrInvalidMessage, len(resp.Items))
	}
	hint := WireErrHint(resp.Err) + 1 + 4
	for i := range resp.Items {
		if err := validateStoredItemFields(&resp.Items[i]); err != nil {
			return nil, err
		}
		hint += QueueStoredItemWireSize(&resp.Items[i])
	}
	w := NewBinWriter(hint)
	w.PutWireError(resp.Err)
	w.PutBool(resp.Truncated)
	w.PutUint32(uint32(len(resp.Items)))
	for i := range resp.Items {
		w.putStoredItem(resp.Items[i])
	}
	return w.Buf, nil
}

func DecodeQueuePeekPointerResp(b []byte) (QueuePeekPointerResp, error) {
	r := NewBinReader(b)
	var resp QueuePeekPointerResp
	var err error
	if resp.Err, err = r.GetWireError(); err != nil {
		return resp, err
	}
	if resp.Err.Code == WireErrNone {
		if resp.Truncated, err = r.GetBool(); err != nil {
			return resp, err
		}
		n, err := r.GetUint32()
		if err != nil {
			return resp, err
		}
		if uint64(n) > uint64(r.Remaining()/queueStoredItemMinWireSize) || n > math.MaxInt32 {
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
	if err := r.CheckDone(); err != nil {
		return resp, err
	}
	return resp, nil
}

// --- QueueScopeStats ---

func EncodeQueueScopeStatsReq(req QueueScopeStatsReq) ([]byte, error) {
	return AppendQueueScopeStatsReq(nil, req)
}

func AppendQueueScopeStatsReq(dst []byte, req QueueScopeStatsReq) ([]byte, error) {
	w := newBinWriterInto(dst, QueueClientHeaderSize+queueScopePathWireSize+1)
	w.putQueueClientHeader(req.Header)
	w.putScopePath(req.Scope)
	w.PutUint8(req.Level)
	return w.Buf, nil
}

func DecodeQueueScopeStatsReq(b []byte) (QueueScopeStatsReq, error) {
	r := NewBinReader(b)
	var req QueueScopeStatsReq
	var err error
	if req.Header, err = r.getQueueClientHeader(); err != nil {
		return req, err
	}
	if req.Scope, err = r.getScopePath(); err != nil {
		return req, err
	}
	if req.Level, err = r.GetUint8(); err != nil {
		return req, err
	}
	if err := r.CheckDone(); err != nil {
		return req, err
	}
	return req, nil
}

func EncodeQueueScopeStatsResp(resp QueueScopeStatsResp) ([]byte, error) {
	hint := WireErrHint(resp.Err)
	if resp.Err.Code == WireErrNone {
		hint += 6 * 8
	}
	w := NewBinWriter(hint)
	w.PutWireError(resp.Err)
	if resp.Err.Code == WireErrNone {
		w.PutInt64(resp.Stats.ReadyCount)
		w.PutInt64(resp.Stats.FutureCount)
		w.PutInt64(resp.Stats.InProgCount)
		w.PutInt64(resp.Stats.ParkedCount)
		w.PutInt64(resp.Stats.ColdCount)
		w.PutInt64(resp.Stats.PointerCount)
	}
	return w.Buf, nil
}

func DecodeQueueScopeStatsResp(b []byte) (QueueScopeStatsResp, error) {
	r := NewBinReader(b)
	var resp QueueScopeStatsResp
	var err error
	if resp.Err, err = r.GetWireError(); err != nil {
		return resp, err
	}
	if resp.Err.Code == WireErrNone {
		if resp.Stats.ReadyCount, err = r.GetInt64(); err != nil {
			return resp, err
		}
		if resp.Stats.FutureCount, err = r.GetInt64(); err != nil {
			return resp, err
		}
		if resp.Stats.InProgCount, err = r.GetInt64(); err != nil {
			return resp, err
		}
		if resp.Stats.ParkedCount, err = r.GetInt64(); err != nil {
			return resp, err
		}
		if resp.Stats.ColdCount, err = r.GetInt64(); err != nil {
			return resp, err
		}
		if resp.Stats.PointerCount, err = r.GetInt64(); err != nil {
			return resp, err
		}
	}
	if err := r.CheckDone(); err != nil {
		return resp, err
	}
	return resp, nil
}

// --- QueueListPointers ---

func EncodeQueueListPointersReq(req QueueListPointersReq) ([]byte, error) {
	return AppendQueueListPointersReq(nil, req)
}

func AppendQueueListPointersReq(dst []byte, req QueueListPointersReq) ([]byte, error) {
	w := newBinWriterInto(dst, QueueClientHeaderSize+queueScopePathWireSize+1+1+16)
	w.putQueueClientHeader(req.Header)
	w.putScopePath(req.Scope)
	w.PutUint8(req.Level)
	w.PutBool(req.HasAfterCursor)
	w.putBytes16(req.AfterPointerHash)
	return w.Buf, nil
}

func DecodeQueueListPointersReq(b []byte) (QueueListPointersReq, error) {
	r := NewBinReader(b)
	var req QueueListPointersReq
	var err error
	if req.Header, err = r.getQueueClientHeader(); err != nil {
		return req, err
	}
	if req.Scope, err = r.getScopePath(); err != nil {
		return req, err
	}
	if req.Level, err = r.GetUint8(); err != nil {
		return req, err
	}
	if req.HasAfterCursor, err = r.GetBool(); err != nil {
		return req, err
	}
	if req.AfterPointerHash, err = r.getBytes16(); err != nil {
		return req, err
	}
	if err := r.CheckDone(); err != nil {
		return req, err
	}
	return req, nil
}

func EncodeQueueListPointersResp(resp QueueListPointersResp) ([]byte, error) {
	if resp.Err.Code != WireErrNone {
		w := NewBinWriter(WireErrHint(resp.Err))
		w.PutWireError(resp.Err)
		return w.Buf, nil
	}
	if uint64(len(resp.Pointers)) > math.MaxUint32 {
		return nil, fmt.Errorf("%w: list pointers count %d exceeds uint32", ErrInvalidMessage, len(resp.Pointers))
	}
	w := NewBinWriter(WireErrHint(resp.Err) + 1 + 4 + len(resp.Pointers)*QueuePointerSummaryWireSize)
	w.PutWireError(resp.Err)
	w.PutBool(resp.Truncated)
	w.PutUint32(uint32(len(resp.Pointers)))
	for i := range resp.Pointers {
		w.putPointerSummary(resp.Pointers[i])
	}
	return w.Buf, nil
}

func DecodeQueueListPointersResp(b []byte) (QueueListPointersResp, error) {
	r := NewBinReader(b)
	var resp QueueListPointersResp
	var err error
	if resp.Err, err = r.GetWireError(); err != nil {
		return resp, err
	}
	if resp.Err.Code == WireErrNone {
		if resp.Truncated, err = r.GetBool(); err != nil {
			return resp, err
		}
		n, err := r.GetUint32()
		if err != nil {
			return resp, err
		}
		if uint64(n) > uint64(r.Remaining()/QueuePointerSummaryWireSize) || n > math.MaxInt32 {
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
	if err := r.CheckDone(); err != nil {
		return resp, err
	}
	return resp, nil
}

// --- QueueReadyPointers ---

func EncodeQueueReadyPointersReq(req QueueReadyPointersReq) ([]byte, error) {
	return AppendQueueReadyPointersReq(nil, req)
}

func AppendQueueReadyPointersReq(dst []byte, req QueueReadyPointersReq) ([]byte, error) {
	w := newBinWriterInto(dst, QueueClientHeaderSize+1+16)
	w.putQueueClientHeader(req.Header)
	w.PutBool(req.HasAfterCursor)
	w.putBytes16(req.AfterPointerHash)
	return w.Buf, nil
}

func DecodeQueueReadyPointersReq(b []byte) (QueueReadyPointersReq, error) {
	r := NewBinReader(b)
	var req QueueReadyPointersReq
	var err error
	if req.Header, err = r.getQueueClientHeader(); err != nil {
		return req, err
	}
	if req.HasAfterCursor, err = r.GetBool(); err != nil {
		return req, err
	}
	if req.AfterPointerHash, err = r.getBytes16(); err != nil {
		return req, err
	}
	if err := r.CheckDone(); err != nil {
		return req, err
	}
	return req, nil
}

func EncodeQueueReadyPointersResp(resp QueueReadyPointersResp) ([]byte, error) {
	if resp.Err.Code != WireErrNone {
		w := NewBinWriter(WireErrHint(resp.Err))
		w.PutWireError(resp.Err)
		return w.Buf, nil
	}
	if uint64(len(resp.Events)) > math.MaxUint32 {
		return nil, fmt.Errorf("%w: ready pointers count %d exceeds uint32", ErrInvalidMessage, len(resp.Events))
	}
	w := NewBinWriter(WireErrHint(resp.Err) + 1 + 4 + len(resp.Events)*QueueReadyEventWireSize)
	w.PutWireError(resp.Err)
	w.PutBool(resp.Truncated)
	w.PutUint32(uint32(len(resp.Events)))
	for i := range resp.Events {
		w.putReadyEvent(resp.Events[i])
	}
	return w.Buf, nil
}

func DecodeQueueReadyPointersResp(b []byte) (QueueReadyPointersResp, error) {
	r := NewBinReader(b)
	var resp QueueReadyPointersResp
	var err error
	if resp.Err, err = r.GetWireError(); err != nil {
		return resp, err
	}
	if resp.Err.Code == WireErrNone {
		if resp.Truncated, err = r.GetBool(); err != nil {
			return resp, err
		}
		n, err := r.GetUint32()
		if err != nil {
			return resp, err
		}
		if uint64(n) > uint64(r.Remaining()/QueueReadyEventWireSize) || n > math.MaxInt32 {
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
	if err := r.CheckDone(); err != nil {
		return resp, err
	}
	return resp, nil
}

// --- QueueMutateItemByID ---

func EncodeQueueMutateItemByIDReq(req QueueMutateItemByIDReq) ([]byte, error) {
	return AppendQueueMutateItemByIDReq(nil, req)
}

func AppendQueueMutateItemByIDReq(dst []byte, req QueueMutateItemByIDReq) ([]byte, error) {
	hint := QueueClientHeaderSize + QueueItemKeyWireSize + 1 + 16 + 1 + 8 + 1 + 8 + 1 + 1
	if req.Req.Pointer != nil {
		hint += QueuePointerKeyWireSize
	}
	w := newBinWriterInto(dst, hint)
	w.putQueueClientHeader(req.Header)
	w.putItemKey(req.Req.ItemIDHash)
	w.putOptPointerKey(req.Req.Pointer)
	w.putBytes16(req.Req.GroupScope)
	w.PutBool(req.Req.Delete)
	w.PutInt64(req.Req.IdempotencyTTLMS)
	w.PutBool(req.Req.HasAtMS)
	w.PutInt64(req.Req.NewAtMS)
	w.PutBool(req.Req.ResetAttempt)
	w.PutBool(req.Req.UnleasedOnly)
	return w.Buf, nil
}

func DecodeQueueMutateItemByIDReq(b []byte) (QueueMutateItemByIDReq, error) {
	r := NewBinReader(b)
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
	if req.Req.Delete, err = r.GetBool(); err != nil {
		return req, err
	}
	if req.Req.IdempotencyTTLMS, err = r.GetInt64(); err != nil {
		return req, err
	}
	if req.Req.HasAtMS, err = r.GetBool(); err != nil {
		return req, err
	}
	if req.Req.NewAtMS, err = r.GetInt64(); err != nil {
		return req, err
	}
	if req.Req.ResetAttempt, err = r.GetBool(); err != nil {
		return req, err
	}
	if req.Req.UnleasedOnly, err = r.GetBool(); err != nil {
		return req, err
	}
	if err := r.CheckDone(); err != nil {
		return req, err
	}
	return req, nil
}

func EncodeQueueMutateItemByIDResp(resp QueueMutateItemByIDResp) ([]byte, error) {
	w := NewBinWriter(WireErrHint(resp.Err))
	w.PutWireError(resp.Err)
	return w.Buf, nil
}

func DecodeQueueMutateItemByIDResp(b []byte) (QueueMutateItemByIDResp, error) {
	r := NewBinReader(b)
	var resp QueueMutateItemByIDResp
	var err error
	if resp.Err, err = r.GetWireError(); err != nil {
		return resp, err
	}
	if err := r.CheckDone(); err != nil {
		return resp, err
	}
	return resp, nil
}

// --- QueueGetSingleton ---

func EncodeQueueGetSingletonReq(req QueueGetSingletonReq) ([]byte, error) {
	return AppendQueueGetSingletonReq(nil, req)
}

func AppendQueueGetSingletonReq(dst []byte, req QueueGetSingletonReq) ([]byte, error) {
	w := newBinWriterInto(dst, QueueClientHeaderSize+16+16)
	w.putQueueClientHeader(req.Header)
	w.putBytes16(req.ScopeL4)
	w.putBytes16(req.KeyHash)
	return w.Buf, nil
}

func DecodeQueueGetSingletonReq(b []byte) (QueueGetSingletonReq, error) {
	r := NewBinReader(b)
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
	if err := r.CheckDone(); err != nil {
		return req, err
	}
	return req, nil
}

func EncodeQueueGetSingletonResp(resp QueueGetSingletonResp) ([]byte, error) {
	hint := WireErrHint(resp.Err)
	if resp.Err.Code == WireErrNone {
		hint += 1 + 16
	}
	w := NewBinWriter(hint)
	w.PutWireError(resp.Err)
	if resp.Err.Code != WireErrNone {
		return w.Buf, nil
	}
	w.PutBool(resp.Found)
	if resp.Found {
		w.putBytes16(resp.GroupID)
	}
	return w.Buf, nil
}

func DecodeQueueGetSingletonResp(b []byte) (QueueGetSingletonResp, error) {
	r := NewBinReader(b)
	var resp QueueGetSingletonResp
	var err error
	if resp.Err, err = r.GetWireError(); err != nil {
		return resp, err
	}
	if resp.Err.Code != WireErrNone {
		if err := r.CheckDone(); err != nil {
			return resp, err
		}
		return resp, nil
	}
	if resp.Found, err = r.GetBool(); err != nil {
		return resp, err
	}
	if resp.Found {
		if resp.GroupID, err = r.getBytes16(); err != nil {
			return resp, err
		}
	}
	if err := r.CheckDone(); err != nil {
		return resp, err
	}
	return resp, nil
}

// --- QueueReleaseSingleton ---

func EncodeQueueReleaseSingletonReq(req QueueReleaseSingletonReq) ([]byte, error) {
	return AppendQueueReleaseSingletonReq(nil, req)
}

func AppendQueueReleaseSingletonReq(dst []byte, req QueueReleaseSingletonReq) ([]byte, error) {
	w := newBinWriterInto(dst, QueueClientHeaderSize+16+16+16)
	w.putQueueClientHeader(req.Header)
	w.putBytes16(req.Req.ScopeL4)
	w.putBytes16(req.Req.KeyHash)
	w.putBytes16(req.Req.ExpectedGroupID)
	return w.Buf, nil
}

func DecodeQueueReleaseSingletonReq(b []byte) (QueueReleaseSingletonReq, error) {
	r := NewBinReader(b)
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
	if err := r.CheckDone(); err != nil {
		return req, err
	}
	return req, nil
}

func EncodeQueueReleaseSingletonResp(resp QueueReleaseSingletonResp) ([]byte, error) {
	hint := WireErrHint(resp.Err)
	if resp.Err.Code == WireErrNone {
		hint += 1 + 16
	}
	w := NewBinWriter(hint)
	w.PutWireError(resp.Err)
	if resp.Err.Code != WireErrNone {
		return w.Buf, nil
	}
	w.PutBool(resp.Released)
	if resp.Released {
		w.putBytes16(resp.PrevGroupID)
	}
	return w.Buf, nil
}

func DecodeQueueReleaseSingletonResp(b []byte) (QueueReleaseSingletonResp, error) {
	r := NewBinReader(b)
	var resp QueueReleaseSingletonResp
	var err error
	if resp.Err, err = r.GetWireError(); err != nil {
		return resp, err
	}
	if resp.Err.Code != WireErrNone {
		if err := r.CheckDone(); err != nil {
			return resp, err
		}
		return resp, nil
	}
	if resp.Released, err = r.GetBool(); err != nil {
		return resp, err
	}
	if resp.Released {
		if resp.PrevGroupID, err = r.getBytes16(); err != nil {
			return resp, err
		}
	}
	if err := r.CheckDone(); err != nil {
		return resp, err
	}
	return resp, nil
}

// --- QueueInspectRun ---

func EncodeQueueInspectRunReq(req QueueInspectRunReq) ([]byte, error) {
	return AppendQueueInspectRunReq(nil, req)
}

func AppendQueueInspectRunReq(dst []byte, req QueueInspectRunReq) ([]byte, error) {
	w := newBinWriterInto(dst, QueueClientHeaderSize+16+16)
	w.putQueueClientHeader(req.Header)
	w.putBytes16(req.ScopeL4)
	w.putBytes16(req.GroupID)
	return w.Buf, nil
}

func DecodeQueueInspectRunReq(b []byte) (QueueInspectRunReq, error) {
	r := NewBinReader(b)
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
	if err := r.CheckDone(); err != nil {
		return req, err
	}
	return req, nil
}

func EncodeQueueInspectRunResp(resp QueueInspectRunResp) ([]byte, error) {
	hint := WireErrHint(resp.Err)
	if resp.Err.Code == WireErrNone {
		hint += 4 + 1 + 1 + 1
	}
	w := NewBinWriter(hint)
	w.PutWireError(resp.Err)
	if resp.Err.Code != WireErrNone {
		return w.Buf, nil
	}
	w.PutUint32(resp.Resp.NormalJobs)
	w.PutBool(resp.Resp.Finalizing)
	w.PutBool(resp.Resp.Tracked)
	w.PutBool(resp.Resp.HasSingleton)
	return w.Buf, nil
}

func DecodeQueueInspectRunResp(b []byte) (QueueInspectRunResp, error) {
	r := NewBinReader(b)
	var resp QueueInspectRunResp
	var err error
	if resp.Err, err = r.GetWireError(); err != nil {
		return resp, err
	}
	if resp.Err.Code != WireErrNone {
		if err := r.CheckDone(); err != nil {
			return resp, err
		}
		return resp, nil
	}
	if resp.Resp.NormalJobs, err = r.GetUint32(); err != nil {
		return resp, err
	}
	if resp.Resp.Finalizing, err = r.GetBool(); err != nil {
		return resp, err
	}
	if resp.Resp.Tracked, err = r.GetBool(); err != nil {
		return resp, err
	}
	if resp.Resp.HasSingleton, err = r.GetBool(); err != nil {
		return resp, err
	}
	if err := r.CheckDone(); err != nil {
		return resp, err
	}
	return resp, nil
}

// --- QueueConfirmLeaseBatch ---

func (w *BinWriter) putConfirmLeaseReq(req stqueue.ConfirmLeaseReq) {
	w.putItemKey(req.ItemIDHash)
	w.PutUint64(req.LeaseToken)
	w.putLogicalLeaseToken(req.LogicalToken)
	w.PutInt64(req.LeaseTTLMS)
	w.PutString(req.ClientID)
}

func (r *BinReader) getConfirmLeaseReq() (stqueue.ConfirmLeaseReq, error) {
	var req stqueue.ConfirmLeaseReq
	var err error
	if req.ItemIDHash, err = r.getItemKey(); err != nil {
		return req, err
	}
	if req.LeaseToken, err = r.GetUint64(); err != nil {
		return req, err
	}
	if req.LogicalToken, err = r.GetLogicalLeaseToken(); err != nil {
		return req, err
	}
	if req.LeaseTTLMS, err = r.GetInt64(); err != nil {
		return req, err
	}
	if req.ClientID, err = r.GetString(); err != nil {
		return req, err
	}
	return req, nil
}

// EncodeQueueConfirmLeaseBatchReq encodes QueueConfirmLeaseBatchReq to compact binary form.
func EncodeQueueConfirmLeaseBatchReq(req QueueConfirmLeaseBatchReq) ([]byte, error) {
	return AppendQueueConfirmLeaseBatchReq(nil, req)
}

func AppendQueueConfirmLeaseBatchReq(dst []byte, req QueueConfirmLeaseBatchReq) ([]byte, error) {
	if uint64(len(req.Req.Items)) > math.MaxUint32 {
		return nil, fmt.Errorf("%w: queue confirm lease batch count exceeds uint32", ErrInvalidMessage)
	}
	hint := QueueClientHeaderSize + 4 + 1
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
	w.PutUint32(uint32(len(req.Req.Items)))
	for i := range req.Req.Items {
		w.putConfirmLeaseReq(req.Req.Items[i])
	}
	if req.Req.Park != nil {
		w.PutBool(true)
		w.putPointerKey(req.Req.Park.Pointer)
		w.PutInt64(req.Req.Park.WakeAtMS)
		w.PutInt64(req.Req.Park.TTLMS)
	} else {
		w.PutBool(false)
	}
	return w.Buf, nil
}

// DecodeQueueConfirmLeaseBatchReq decodes QueueConfirmLeaseBatchReq from binary bytes.
func DecodeQueueConfirmLeaseBatchReq(b []byte) (QueueConfirmLeaseBatchReq, error) {
	r := NewBinReader(b)
	var req QueueConfirmLeaseBatchReq
	var err error
	if req.Header, err = r.getQueueClientHeader(); err != nil {
		return req, err
	}
	n, err := r.GetUint32()
	if err != nil {
		return req, err
	}
	if uint64(n) > uint64(r.Remaining()/queueConfirmLeaseMinWireSize) || n > math.MaxInt32 {
		return req, fmt.Errorf("%w: queue confirm lease batch item count %d exceeds remaining %d", ErrInvalidMessage, n, r.Remaining())
	}
	if n > 0 {
		req.Req.Items = make([]stqueue.ConfirmLeaseReq, int(n))
		for i := range req.Req.Items {
			if req.Req.Items[i], err = r.getConfirmLeaseReq(); err != nil {
				return req, err
			}
		}
	}
	hasPark, err := r.GetBool()
	if err != nil {
		return req, err
	}
	if hasPark {
		var p stqueue.ConfirmLeasePark
		if p.Pointer, err = r.getPointerKey(); err != nil {
			return req, err
		}
		if p.WakeAtMS, err = r.GetInt64(); err != nil {
			return req, err
		}
		if p.TTLMS, err = r.GetInt64(); err != nil {
			return req, err
		}
		req.Req.Park = &p
	}
	if err := r.CheckDone(); err != nil {
		return req, err
	}
	return req, nil
}

// EncodeQueueConfirmLeaseBatchResp encodes QueueConfirmLeaseBatchResp to compact binary form.
func EncodeQueueConfirmLeaseBatchResp(resp QueueConfirmLeaseBatchResp) ([]byte, error) {
	return appendQueueConfirmLeaseBatchResp(nil, resp)
}

func queueConfirmLeaseBatchRespHint(resp *QueueConfirmLeaseBatchResp) (int, error) {
	hint := WireErrHint(resp.Err)
	if resp.Err.Code == WireErrNone {
		if uint64(len(resp.Results)) > math.MaxUint32 {
			return 0, fmt.Errorf("%w: queue confirm lease batch result count exceeds uint32", ErrInvalidMessage)
		}
		hint += 4
		for i := range resp.Results {
			hint += WireErrHint(resp.Results[i].Err)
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
	w.PutWireError(resp.Err)
	if resp.Err.Code == WireErrNone {
		w.PutUint32(uint32(len(resp.Results)))
		for i := range resp.Results {
			w.PutWireError(resp.Results[i].Err)
			if resp.Results[i].Err.Code == WireErrNone {
				w.PutInt64(resp.Results[i].LeaseExpiresAtMS)
			}
		}
	}
	return w.Buf
}

func EncodeQueueConfirmLeaseBatchRespMaybePooled(poolResp bool, resp QueueConfirmLeaseBatchResp) ([]byte, *[]byte, error) {
	hint, err := queueConfirmLeaseBatchRespHint(&resp)
	if err != nil {
		return nil, nil, err
	}
	if !poolResp {
		return appendQueueConfirmLeaseBatchRespWithHint(nil, resp, hint), nil, nil
	}
	bp := AcquireBinBuf(hint)
	b := appendQueueConfirmLeaseBatchRespWithHint((*bp)[:0], resp, hint)
	*bp = b
	return b, bp, nil
}

// DecodeQueueConfirmLeaseBatchResp decodes QueueConfirmLeaseBatchResp from binary bytes.
func DecodeQueueConfirmLeaseBatchResp(b []byte) (QueueConfirmLeaseBatchResp, error) {
	r := NewBinReader(b)
	var resp QueueConfirmLeaseBatchResp
	var err error
	if resp.Err, err = r.GetWireError(); err != nil {
		return resp, err
	}
	if resp.Err.Code == WireErrNone {
		n, err := r.GetUint32()
		if err != nil {
			return resp, err
		}
		if uint64(n) > uint64(r.Remaining()/queueConfirmBatchItemMinWireSize) || n > math.MaxInt32 {
			return resp, fmt.Errorf("%w: queue confirm lease batch result count %d exceeds remaining %d", ErrInvalidMessage, n, r.Remaining())
		}
		if n > 0 {
			resp.Results = make([]QueueConfirmLeaseBatchItemResp, int(n))
			for i := range resp.Results {
				if resp.Results[i].Err, err = r.GetWireError(); err != nil {
					return resp, err
				}
				if resp.Results[i].Err.Code == WireErrNone {
					if resp.Results[i].LeaseExpiresAtMS, err = r.GetInt64(); err != nil {
						return resp, err
					}
				}
			}
		}
	}
	if err := r.CheckDone(); err != nil {
		return resp, err
	}
	return resp, nil
}

// --- QueueAckLeaseBatch ---

// EncodeQueueAckLeaseBatchReq encodes QueueAckLeaseBatchReq to compact binary form.
func EncodeQueueAckLeaseBatchReq(req QueueAckLeaseBatchReq) ([]byte, error) {
	return AppendQueueAckLeaseBatchReq(nil, req)
}

func AppendQueueAckLeaseBatchReq(dst []byte, req QueueAckLeaseBatchReq) ([]byte, error) {
	if uint64(len(req.Req.Items)) > math.MaxUint32 {
		return nil, fmt.Errorf("%w: queue ack lease batch count exceeds uint32", ErrInvalidMessage)
	}
	hint := QueueClientHeaderSize + 4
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
	w.PutUint32(uint32(len(req.Req.Items)))
	for i := range req.Req.Items {
		w.putAckLeaseReq(req.Req.Items[i])
	}
	return w.Buf, nil
}

// DecodeQueueAckLeaseBatchReq decodes QueueAckLeaseBatchReq from binary bytes.
func DecodeQueueAckLeaseBatchReq(b []byte) (QueueAckLeaseBatchReq, error) {
	r := NewBinReader(b)
	var req QueueAckLeaseBatchReq
	var err error
	if req.Header, err = r.getQueueClientHeader(); err != nil {
		return req, err
	}
	n, err := r.GetUint32()
	if err != nil {
		return req, err
	}
	if uint64(n) > uint64(r.Remaining()/queueAckLeaseMinWireSize) || n > math.MaxInt32 {
		return req, fmt.Errorf("%w: queue ack lease batch item count %d exceeds remaining %d", ErrInvalidMessage, n, r.Remaining())
	}
	if n > 0 {
		req.Req.Items = make([]stqueue.AckLeaseReq, int(n))
		for i := range req.Req.Items {
			if req.Req.Items[i], err = r.getAckLeaseReq(); err != nil {
				return req, err
			}
		}
	}
	if err := r.CheckDone(); err != nil {
		return req, err
	}
	return req, nil
}

// EncodeQueueAckLeaseBatchResp encodes QueueAckLeaseBatchResp to compact binary form.
func EncodeQueueAckLeaseBatchResp(resp QueueAckLeaseBatchResp) ([]byte, error) {
	return appendQueueAckLeaseBatchResp(nil, resp)
}

func queueAckLeaseBatchRespHint(resp *QueueAckLeaseBatchResp) (int, error) {
	hint := WireErrHint(resp.Err)
	if resp.Err.Code == WireErrNone {
		if uint64(len(resp.Results)) > math.MaxUint32 {
			return 0, fmt.Errorf("%w: queue ack lease batch result count exceeds uint32", ErrInvalidMessage)
		}
		hint += 4
		for i := range resp.Results {
			hint += WireErrHint(resp.Results[i].Err)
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
	w.PutWireError(resp.Err)
	if resp.Err.Code == WireErrNone {
		w.PutUint32(uint32(len(resp.Results)))
		for i := range resp.Results {
			w.PutWireError(resp.Results[i].Err)
		}
	}
	return w.Buf
}

func EncodeQueueAckLeaseBatchRespMaybePooled(poolResp bool, resp QueueAckLeaseBatchResp) ([]byte, *[]byte, error) {
	hint, err := queueAckLeaseBatchRespHint(&resp)
	if err != nil {
		return nil, nil, err
	}
	if !poolResp {
		return appendQueueAckLeaseBatchRespWithHint(nil, resp, hint), nil, nil
	}
	bp := AcquireBinBuf(hint)
	b := appendQueueAckLeaseBatchRespWithHint((*bp)[:0], resp, hint)
	*bp = b
	return b, bp, nil
}

// DecodeQueueAckLeaseBatchResp decodes QueueAckLeaseBatchResp from binary bytes.
func DecodeQueueAckLeaseBatchResp(b []byte) (QueueAckLeaseBatchResp, error) {
	r := NewBinReader(b)
	var resp QueueAckLeaseBatchResp
	var err error
	if resp.Err, err = r.GetWireError(); err != nil {
		return resp, err
	}
	if resp.Err.Code == WireErrNone {
		n, err := r.GetUint32()
		if err != nil {
			return resp, err
		}
		if uint64(n) > uint64(r.Remaining()/queueAckBatchItemMinWireSize) || n > math.MaxInt32 {
			return resp, fmt.Errorf("%w: queue ack lease batch result count %d exceeds remaining %d", ErrInvalidMessage, n, r.Remaining())
		}
		if n > 0 {
			resp.Results = make([]QueueAckLeaseBatchItemResp, int(n))
			for i := range resp.Results {
				if resp.Results[i].Err, err = r.GetWireError(); err != nil {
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

// --- QueueClaimWorkNode ---

// EncodeQueueClaimWorkNodeReq encodes QueueClaimWorkNodeReq to compact binary
// form, storing Req.MaxWait as MaxWaitMS (int64 milliseconds).
func EncodeQueueClaimWorkNodeReq(req QueueClaimWorkNodeReq) ([]byte, error) {
	return AppendQueueClaimWorkNodeReq(nil, req)
}

func AppendQueueClaimWorkNodeReq(dst []byte, req QueueClaimWorkNodeReq) ([]byte, error) {
	if uint64(len(req.Req.ClientID)) > math.MaxUint32 {
		return nil, fmt.Errorf("%w: queue claim work node ClientID exceeds uint32", ErrInvalidMessage)
	}
	if uint64(len(req.Req.ShardIDs)) > math.MaxUint32 {
		return nil, fmt.Errorf("%w: queue claim work node ShardIDs count exceeds uint32", ErrInvalidMessage)
	}
	hint := QueueClientHeaderSize + 16 + 8 + 4 + len(req.Req.ClientID) + 8 + 8 + 1 + 8 + 8 + 4 + 4*len(req.Req.ShardIDs)
	w := newBinWriterInto(dst, hint)
	w.putQueueClientHeader(req.Header)
	w.putBytes16(req.Req.OwnerID)
	w.PutUint64(req.Req.Seq)
	w.PutString(req.Req.ClientID)
	w.PutInt64(int64(req.Req.MaxItems))
	w.PutInt64(req.Req.LeaseTTLMS)
	w.PutBool(req.Req.Provisional)
	w.PutInt64(req.Req.LookaheadMS)
	w.PutInt64(req.Req.MaxWait.Milliseconds())
	w.PutUint32(uint32(len(req.Req.ShardIDs)))
	for _, sid := range req.Req.ShardIDs {
		w.PutUint32(sid)
	}
	return w.Buf, nil
}

// DecodeQueueClaimWorkNodeReq decodes QueueClaimWorkNodeReq from binary bytes.
func DecodeQueueClaimWorkNodeReq(b []byte) (QueueClaimWorkNodeReq, error) {
	r := NewBinReader(b)
	var req QueueClaimWorkNodeReq
	var err error
	if req.Header, err = r.getQueueClientHeader(); err != nil {
		return req, err
	}
	if req.Req.OwnerID, err = r.getBytes16(); err != nil {
		return req, err
	}
	if req.Req.Seq, err = r.GetUint64(); err != nil {
		return req, err
	}
	if req.Req.ClientID, err = r.GetString(); err != nil {
		return req, err
	}
	maxItems, err := r.GetInt64()
	if err != nil {
		return req, err
	}
	req.Req.MaxItems = int(maxItems)
	if req.Req.LeaseTTLMS, err = r.GetInt64(); err != nil {
		return req, err
	}
	if req.Req.Provisional, err = r.GetBool(); err != nil {
		return req, err
	}
	if req.Req.LookaheadMS, err = r.GetInt64(); err != nil {
		return req, err
	}
	maxWaitMS, err := r.GetInt64()
	if err != nil {
		return req, err
	}
	const maxDurationMS = math.MaxInt64 / int64(time.Millisecond)
	if maxWaitMS > maxDurationMS || maxWaitMS < -maxDurationMS {
		return req, fmt.Errorf("%w: queue claim work node MaxWaitMS %d overflows duration", ErrInvalidMessage, maxWaitMS)
	}
	req.Req.MaxWait = time.Duration(maxWaitMS) * time.Millisecond
	nShards, err := r.GetUint32()
	if err != nil {
		return req, err
	}
	if uint64(nShards) > uint64(r.Remaining()/4) || nShards > math.MaxInt32 {
		return req, fmt.Errorf("%w: implausible queue claim work node shard count %d", ErrInvalidMessage, nShards)
	}
	if nShards > 0 {
		req.Req.ShardIDs = make([]uint32, int(nShards))
		for i := range req.Req.ShardIDs {
			if req.Req.ShardIDs[i], err = r.GetUint32(); err != nil {
				return req, err
			}
		}
	}
	if err := r.CheckDone(); err != nil {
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
		return WireErrHint(resp.Err), nil
	}
	if uint64(len(resp.Resp.Resp.Items)) > math.MaxUint32 {
		return 0, fmt.Errorf("%w: queue claim work node item count %d exceeds uint32", ErrInvalidMessage, len(resp.Resp.Resp.Items))
	}
	hint := WireErrHint(resp.Err) + 4 + 8 + 4 + QueuePointerKeyWireSize + 8 + 8 + 2 + 4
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
		hint += QueueClaimedItemMinWireSize + len(it.ItemID) + len(it.ConstraintKeys) + len(it.Payload) + len(it.ClientID)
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
	w.PutWireError(resp.Err)
	if resp.Err.Code != WireErrNone {
		return w.Buf
	}
	w.PutUint32(resp.Resp.ShardID)
	w.PutInt64(resp.Resp.NextWakeMS)
	w.PutUint32(resp.Resp.PrimaryShardCount)
	w.putPointerKey(resp.Resp.Resp.Pointer)
	w.PutInt64(resp.Resp.Resp.RemainingCount)
	w.PutInt64(resp.Resp.Resp.NextAtMS)
	w.PutUint16(resp.Resp.Resp.Priority)
	w.PutUint32(uint32(len(resp.Resp.Resp.Items)))
	for i := range resp.Resp.Resp.Items {
		w.putClaimedItem(resp.Resp.Resp.Items[i])
	}
	return w.Buf
}

func EncodeQueueClaimWorkNodeRespMaybePooled(poolResp bool, resp QueueClaimWorkNodeResp) ([]byte, *[]byte, error) {
	hint, err := queueClaimWorkNodeRespHint(&resp)
	if err != nil {
		return nil, nil, err
	}
	if !poolResp {
		return appendQueueClaimWorkNodeRespWithHint(nil, resp, hint), nil, nil
	}
	bp := AcquireBinBuf(hint)
	b := appendQueueClaimWorkNodeRespWithHint((*bp)[:0], resp, hint)
	*bp = b
	return b, bp, nil
}

// DecodeQueueClaimWorkNodeResp decodes QueueClaimWorkNodeResp from binary bytes.
func DecodeQueueClaimWorkNodeResp(b []byte) (QueueClaimWorkNodeResp, error) {
	r := NewBinReader(b)
	var resp QueueClaimWorkNodeResp
	var err error
	if resp.Err, err = r.GetWireError(); err != nil {
		return resp, err
	}
	if resp.Err.Code == WireErrNone {
		if resp.Resp.ShardID, err = r.GetUint32(); err != nil {
			return resp, err
		}
		if resp.Resp.NextWakeMS, err = r.GetInt64(); err != nil {
			return resp, err
		}
		if resp.Resp.PrimaryShardCount, err = r.GetUint32(); err != nil {
			return resp, err
		}
		if resp.Resp.Resp.Pointer, err = r.getPointerKey(); err != nil {
			return resp, err
		}
		if resp.Resp.Resp.RemainingCount, err = r.GetInt64(); err != nil {
			return resp, err
		}
		if resp.Resp.Resp.NextAtMS, err = r.GetInt64(); err != nil {
			return resp, err
		}
		if resp.Resp.Resp.Priority, err = r.GetUint16(); err != nil {
			return resp, err
		}
		n, err := r.GetUint32()
		if err != nil {
			return resp, err
		}
		if uint64(n) > uint64(r.Remaining()/QueueClaimedItemMinWireSize) || n > math.MaxInt32 {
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
	if err := r.CheckDone(); err != nil {
		return resp, err
	}
	return resp, nil
}

// --- QueueEnqueueBatch ---

func ValidateEnqueueBatchItemFields(r *stqueue.EnqueueReq) error {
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

func (r *BinReader) getBoundedBytesWithBorrow(maxLen int, borrow bool, label string) ([]byte, error) {
	n, err := r.GetUint32()
	if err != nil {
		return nil, err
	}
	if uint64(n) > uint64(maxLen) {
		return nil, fmt.Errorf("%w: %s length %d exceeds max %d", ErrInvalidMessage, label, n, maxLen)
	}
	if uint64(n) > uint64(r.Remaining()) {
		return nil, fmt.Errorf("%w: truncated %s len=%d rem=%d", ErrInvalidMessage, label, n, r.Remaining())
	}
	if n == 0 {
		return nil, nil
	}
	if borrow {
		out := r.B[r.Off : r.Off+int(n) : r.Off+int(n)]
		r.Off += int(n)
		return out, nil
	}
	out := make([]byte, int(n))
	copy(out, r.B[r.Off:r.Off+int(n)])
	r.Off += int(n)
	return out, nil
}

func (r *BinReader) getEnqueueBatchItemWithBorrow(borrow bool) (stqueue.EnqueueReq, error) {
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
	if req.AtMS, err = r.GetInt64(); err != nil {
		return req, err
	}
	if req.Flags, err = r.GetUint16(); err != nil {
		return req, err
	}
	if req.Attempt, err = r.GetUint32(); err != nil {
		return req, err
	}
	if req.PointerFlags, err = r.GetUint16(); err != nil {
		return req, err
	}
	if req.Sequential, err = r.GetBool(); err != nil {
		return req, err
	}
	if req.ConstraintKeys, err = r.getBoundedBytesWithBorrow(stqueue.MaxConstraintKeysBytes, borrow, "queue enqueue batch ConstraintKeys"); err != nil {
		return req, err
	}
	if req.Payload, err = r.getBoundedBytesWithBorrow(stqueue.MaxItemPayloadBytes, borrow, "queue enqueue batch Payload"); err != nil {
		return req, err
	}
	if req.RawKeyHash, err = r.GetUint64(); err != nil {
		return req, err
	}
	if req.KeySample, err = r.getBoundedBytesWithBorrow(tcp.MaxBulkFrameBytes, borrow, "queue enqueue batch KeySample"); err != nil {
		return req, err
	}
	if req.PriorityHint, err = r.GetUint16(); err != nil {
		return req, err
	}
	if req.PriorityVersion, err = r.GetUint64(); err != nil {
		return req, err
	}
	if req.PriorityScopeLevel, err = r.GetUint8(); err != nil {
		return req, err
	}
	if req.SingletonKeyHash, err = r.getBytes16(); err != nil {
		return req, err
	}
	if req.HasSingletonKey, err = r.GetBool(); err != nil {
		return req, err
	}
	flags, err := r.GetUint8()
	if err != nil {
		return req, err
	}
	req.TrackSingleton = flags&QueueEnqueueFlagTrackSingleton != 0
	req.FinalizeOnEmpty = flags&QueueEnqueueFlagFinalizeOnEmpty != 0
	return req, nil
}

// EncodeQueueEnqueueBatchReq encodes QueueEnqueueBatchReq to compact binary form.
func EncodeQueueEnqueueBatchReq(req QueueEnqueueBatchReq) ([]byte, error) {
	return AppendQueueEnqueueBatchReq(nil, req)
}

func AppendQueueEnqueueBatchReq(dst []byte, req QueueEnqueueBatchReq) ([]byte, error) {
	if len(req.Items) == 0 || len(req.Items) > MaxEnqueueBatchItems {
		return nil, fmt.Errorf("%w: queue enqueue batch item count %d must be in [1, %d]: %w",
			ErrInvalidMessage, len(req.Items), MaxEnqueueBatchItems, stqueue.ErrInvalidArg)
	}
	total := uint64(QueueClientHeaderSize) + 4
	for i := range req.Items {
		it := &req.Items[i]
		if err := ValidateEnqueueBatchItemFields(it); err != nil {
			return nil, err
		}
		itemBytes := uint64(QueueEnqueueReqMinWireSize) +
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
	w.PutUint32(uint32(len(req.Items)))
	for i := range req.Items {
		w.putEnqueueReq(req.Items[i])
	}
	return w.Buf, nil
}

// DecodeQueueEnqueueBatchReq decodes QueueEnqueueBatchReq from binary bytes.
func DecodeQueueEnqueueBatchReq(b []byte) (QueueEnqueueBatchReq, error) {
	return decodeQueueEnqueueBatchReq(b, false)
}

// decodeQueueEnqueueBatchReqBorrowed decodes QueueEnqueueBatchReq while
// borrowing ItemID, ConstraintKeys, Payload, and KeySample directly from b.
// Callers must not retain those slices after b is reused or released.
func DecodeQueueEnqueueBatchReqBorrowed(b []byte) (QueueEnqueueBatchReq, error) {
	return decodeQueueEnqueueBatchReq(b, true)
}

func decodeQueueEnqueueBatchReq(b []byte, borrow bool) (QueueEnqueueBatchReq, error) {
	if len(b) > tcp.MaxBulkFrameBytes {
		return QueueEnqueueBatchReq{}, fmt.Errorf("%w: queue enqueue batch request size %d exceeds max bulk frame size %d: %w",
			ErrInvalidMessage, len(b), tcp.MaxBulkFrameBytes, tcp.ErrFrameTooLarge)
	}
	r := NewBinReader(b)
	var req QueueEnqueueBatchReq
	var err error
	if req.Header, err = r.getQueueClientHeader(); err != nil {
		return req, err
	}
	n, err := r.GetUint32()
	if err != nil {
		return req, err
	}
	if n == 0 || n > MaxEnqueueBatchItems {
		return req, fmt.Errorf("%w: queue enqueue batch item count %d must be in [1, %d]", ErrInvalidMessage, n, MaxEnqueueBatchItems)
	}
	if uint64(n) > uint64(r.Remaining()/QueueEnqueueReqMinWireSize) {
		return req, fmt.Errorf("%w: queue enqueue batch item count %d exceeds remaining %d", ErrInvalidMessage, n, r.Remaining())
	}
	req.Items = make([]stqueue.EnqueueReq, int(n))
	for i := range req.Items {
		if req.Items[i], err = r.getEnqueueBatchItemWithBorrow(borrow); err != nil {
			return req, err
		}
	}
	if err := r.CheckDone(); err != nil {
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
			itemBytes += 8 + QueueItemKeyWireSize
		case WireErrQueueDuplicateItem:
			itemBytes += QueueItemKeyWireSize + 16
		case WireErrQueueIdempotentDuplicate:
			itemBytes += QueueItemKeyWireSize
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
	w.PutWireError(resp.Err)
	if resp.Err.Code != WireErrNone {
		return w.Buf
	}
	w.PutUint32(uint32(len(resp.Results)))
	for i := range resp.Results {
		it := &resp.Results[i]
		w.PutWireError(it.Err)
		switch it.Err.Code {
		case WireErrNone:
			w.PutUint64(it.LSN)
			w.putItemKey(it.ItemIDHash)
		case WireErrQueueDuplicateItem:
			w.putItemKey(it.ItemIDHash)
			w.putBytes16(it.ExistingGroupID)
		case WireErrQueueIdempotentDuplicate:
			w.putItemKey(it.ItemIDHash)
		}
	}
	return w.Buf
}

func EncodeQueueEnqueueBatchRespMaybePooled(poolResp bool, resp QueueEnqueueBatchResp) ([]byte, *[]byte, error) {
	hint, err := queueEnqueueBatchRespHint(&resp)
	if err != nil {
		return nil, nil, err
	}
	if !poolResp {
		return appendQueueEnqueueBatchRespWithHint(nil, resp, hint), nil, nil
	}
	bp := AcquireBinBuf(hint)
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
	r := NewBinReader(b)
	var resp QueueEnqueueBatchResp
	var err error
	if resp.Err, err = r.GetWireError(); err != nil {
		return resp, err
	}
	if resp.Err.Code == WireErrNone {
		n, err := r.GetUint32()
		if err != nil {
			return resp, err
		}
		if n > MaxEnqueueBatchItems {
			return resp, fmt.Errorf("%w: queue enqueue batch result count %d exceeds max %d", ErrInvalidMessage, n, MaxEnqueueBatchItems)
		}
		if uint64(n) > uint64(r.Remaining()/queueEnqueueBatchItemMinWireSize) {
			return resp, fmt.Errorf("%w: queue enqueue batch result count %d exceeds remaining %d", ErrInvalidMessage, n, r.Remaining())
		}
		if n > 0 {
			resp.Results = make([]QueueEnqueueBatchItemResp, int(n))
			for i := range resp.Results {
				it := &resp.Results[i]
				if it.Err, err = r.GetWireError(); err != nil {
					return resp, err
				}
				switch it.Err.Code {
				case WireErrNone:
					if it.LSN, err = r.GetUint64(); err != nil {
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
	if err := r.CheckDone(); err != nil {
		return resp, err
	}
	return resp, nil
}
