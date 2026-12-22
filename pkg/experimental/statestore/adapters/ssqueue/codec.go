package ssqueue

import (
	"bytes"
	"encoding/binary"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"sort"
	"strings"
	"time"
	"unicode/utf8"

	"github.com/cespare/xxhash/v2"
	"github.com/google/uuid"
	"github.com/inngest/inngest/pkg/constraintapi"
	"github.com/inngest/inngest/pkg/execution/queue"
	"github.com/inngest/inngest/pkg/execution/state"
	"github.com/inngest/inngest/pkg/experimental/statestore/partition"
	stqueue "github.com/inngest/inngest/pkg/experimental/statestore/queue"
	pb "github.com/inngest/inngest/proto/gen/queue/v1"
	"github.com/oklog/ulid/v2"
	"google.golang.org/protobuf/proto"
)

// systemScopeNamespace is a fixed UUIDv5 namespace for mapping system queue
// names ("system:<name>") to deterministic 16-byte ScopePath.L4 identifiers.
var systemScopeNamespace = uuid.MustParse("6f24b7be-8b88-4c56-b7a2-5b55db809c6d")

// SystemScopeID returns the deterministic 16-byte L4 scope identifier for a
// system queue name.
func SystemScopeID(queueName string) [16]byte {
	return uuid.NewSHA1(systemScopeNamespace, []byte("system:"+queueName))
}

// ScopePathForItem maps a QueueItem to a fixed 64-byte statestore ScopePath:
// L1 = AccountID, L2 = WorkspaceID/EnvID, L3 = AppID, L4 = FunctionID (or
// SystemScopeID(*QueueName) for system queues).
func ScopePathForItem(item queue.QueueItem) stqueue.ScopePath {
	wsID := item.Data.Identifier.WorkspaceID
	if wsID == uuid.Nil {
		wsID = item.WorkspaceID
	}
	fnID := item.FunctionID
	if fnID == uuid.Nil {
		fnID = item.Data.Identifier.WorkflowID
	}

	sp := stqueue.ScopePath{
		L1: item.Data.Identifier.AccountID,
		L2: wsID,
		L3: item.Data.Identifier.AppID,
		L4: fnID,
	}
	if qn := queueNameForItem(item); qn != "" {
		sp.L4 = SystemScopeID(qn)
	}
	return sp
}

// ScopePathForScope maps a queue.Scope (plus optional system queue name) to a
// statestore ScopePath.
func ScopePathForScope(scope queue.Scope, systemQueueName string) stqueue.ScopePath {
	sp := stqueue.ScopePath{
		L1: scope.AccountID,
		L2: scope.EnvID,
		L4: scope.FunctionID,
	}
	if scope.IsSystem && systemQueueName != "" {
		sp.L4 = SystemScopeID(systemQueueName)
	}
	return sp
}

func queueNameForItem(item queue.QueueItem) string {
	if item.QueueName != nil && *item.QueueName != "" {
		return *item.QueueName
	}
	if item.Data.QueueName != nil && *item.Data.QueueName != "" {
		return *item.Data.QueueName
	}
	return ""
}

// DefaultBucketKeyForItem computes the default key-queue routing BucketKey
// (and optional KeySample for observability sketches) for item.
//
// BucketVer is WorkflowVersion. BucketID hashes (isStart, concurrency exprs,
// throttle expr). KeyHash hashes the canonical evaluated concurrency/throttle
// key values so items sharing the same flow-control key bucket together while
// unrelated keys never head-of-line block each other.
func DefaultBucketKeyForItem(item queue.QueueItem) BucketKey {
	scope := ScopePathForItem(item)
	var bucketVer uint32
	if item.Data.Identifier.WorkflowVersion > 0 {
		bucketVer = uint32(item.Data.Identifier.WorkflowVersion)
	}

	// System queues map to a single bucket per queue name.
	if qn := queueNameForItem(item); qn != "" {
		return BucketKey{
			Scope:     scope,
			BucketVer: 0,
			BucketID:  xxhash.Sum64String("system:" + qn),
			KeyHash:   0,
			KeySample: []byte(qn),
		}
	}

	// Queue-generated finalize jobs live in the dedicated FinalizeBucketID.
	if item.Data.Kind == queue.KindFinalize {
		return BucketKey{
			Scope:    scope,
			BucketID: stqueue.FinalizeBucketID,
		}
	}

	isStart := item.Data.Kind == queue.KindStart
	ccks := item.Data.GetConcurrencyKeys()

	// Canonicalize concurrency key expressions and values so ordering is stable.
	type ckPair struct {
		expr string
		val  string
	}
	pairs := make([]ckPair, 0, len(ccks))
	for _, ck := range ccks {
		expr := ck.Hash
		if expr == "" {
			expr = ck.Key
		}
		pairs = append(pairs, ckPair{expr: expr, val: ck.Key})
	}
	sort.Slice(pairs, func(i, j int) bool {
		if pairs[i].expr != pairs[j].expr {
			return pairs[i].expr < pairs[j].expr
		}
		return pairs[i].val < pairs[j].val
	})

	var bucketBuilder strings.Builder
	if isStart {
		bucketBuilder.WriteString("start")
	} else {
		bucketBuilder.WriteString("edge")
	}
	for _, p := range pairs {
		bucketBuilder.WriteByte('|')
		bucketBuilder.WriteString(p.expr)
	}
	if isStart && item.Data.Throttle != nil {
		bucketBuilder.WriteString("|thr:")
		if item.Data.Throttle.KeyExpressionHash != "" {
			bucketBuilder.WriteString(item.Data.Throttle.KeyExpressionHash)
		} else {
			bucketBuilder.WriteString("fn")
		}
	}

	var keyHash uint64
	var keySample []byte
	if len(pairs) > 0 || (isStart && item.Data.Throttle != nil && item.Data.Throttle.Key != "") {
		var keyBuilder strings.Builder
		for i, p := range pairs {
			if i > 0 {
				keyBuilder.WriteByte('|')
			}
			keyBuilder.WriteString(p.val)
		}
		if isStart && item.Data.Throttle != nil && item.Data.Throttle.Key != "" {
			if keyBuilder.Len() > 0 {
				keyBuilder.WriteByte('|')
			}
			keyBuilder.WriteString("t:")
			keyBuilder.WriteString(item.Data.Throttle.Key)
		}
		ks := keyBuilder.String()
		keyHash = xxhash.Sum64String(ks)
		keySample = trimUTF8Bytes(ks, 64)
	}

	return BucketKey{
		Scope:     scope,
		BucketVer: bucketVer,
		BucketID:  xxhash.Sum64String(bucketBuilder.String()),
		KeyHash:   keyHash,
		KeySample: keySample,
	}
}

// trimUTF8Bytes returns a byte slice prefix of s at most maxBytes long without
// splitting a multi-byte UTF-8 rune.
func trimUTF8Bytes(s string, maxBytes int) []byte {
	if len(s) <= maxBytes {
		return []byte(s)
	}
	n := maxBytes
	for n > 0 && !utf8.RuneStart(s[n]) {
		n--
	}
	return []byte(s[:n])
}

// PointerKeyForItem computes the deterministic statestore PointerKey and
// optional KeySample for observability sketches.
func PointerKeyForItem(item queue.QueueItem) (stqueue.PointerKey, []byte) {
	bk := DefaultBucketKeyForItem(item)
	return bk.PointerKey(), bk.KeySample
}

// mixBucketCount folds bucketCount into bucketID without heap allocations so
// bucket-count transitions (e.g. Free 4 -> Paid 16 -> Enterprise 2^21) never
// collide with legacy buckets while legacy buckets drain and auto-prune cleanly.
func mixBucketCount(bucketID uint64, bucketCount uint32) uint64 {
	var buf [12]byte
	binary.LittleEndian.PutUint64(buf[0:8], bucketID)
	binary.LittleEndian.PutUint32(buf[8:12], bucketCount)
	return xxhash.Sum64(buf[:])
}

const finalizeJobIDPrefix = "finalize:"

// FinalizeJobID returns the deterministic UTF-8 QueueItem.ID for a
// queue-generated finalize job F belonging to runID.
func FinalizeJobID(runID ulid.ULID) string {
	return finalizeJobIDPrefix + runID.String()
}

func parseFinalizeJobIDHash(itemID string) (stqueue.ItemKey, bool) {
	rest, ok := strings.CutPrefix(itemID, finalizeJobIDPrefix)
	if !ok {
		return stqueue.ItemKey{}, false
	}
	runID, err := ulid.ParseStrict(rest)
	if err != nil {
		return stqueue.ItemKey{}, false
	}
	return stqueue.FinalizeItemKey([16]byte(runID)), true
}

// ItemIDHash returns the 128-bit statestore item key for a queue item's stored ID.
func ItemIDHash(itemID string) stqueue.ItemKey {
	return stqueue.HashItemID([]byte(itemID))
}

func itemIDHashForItem(item queue.QueueItem) stqueue.ItemKey {
	if item.Data.Kind == queue.KindFinalize && item.ID == FinalizeJobID(item.Data.Identifier.RunID) {
		return stqueue.FinalizeItemKey([16]byte(item.Data.Identifier.RunID))
	}
	return ItemIDHash(item.ID)
}

func isFinalizeItem(flags uint16, ptr stqueue.PointerKey) bool {
	return flags&stqueue.ItemFlagFinalize != 0 || stqueue.IsFinalizePointer(ptr)
}

func finalizeJobID(groupID [16]byte, itemID []byte) string {
	runID := ulid.ULID(groupID)
	if len(itemID) == 0 || bytes.Equal(itemID, stqueue.FinalizeItemID(groupID)) {
		return FinalizeJobID(runID)
	}
	if utf8.Valid(itemID) {
		return string(itemID)
	}
	return hex.EncodeToString(itemID)
}

func synthesizeFinalizeItem(
	ptr stqueue.PointerKey,
	groupID [16]byte,
	itemID []byte,
	atMS int64,
	attempt uint32,
	scavengeCount uint32,
	inProgress bool,
	leaseToken uint64,
	logicalToken stqueue.LogicalLeaseToken,
	leaseExpiresAtMS int64,
) queue.QueueItem {
	acctID := uuid.UUID(ptr.Scope.L1)
	wsID := uuid.UUID(ptr.Scope.L2)
	appID := uuid.UUID(ptr.Scope.L3)
	fnID := uuid.UUID(ptr.Scope.L4)
	runID := ulid.ULID(groupID)

	id := finalizeJobID(groupID, itemID)
	idCopy := id
	var (
		at         time.Time
		enqueuedAt time.Time
		qiAtMS     int64
	)
	if atMS > 0 {
		at = time.UnixMilli(atMS)
		enqueuedAt = at
		qiAtMS = atMS
	}

	qi := queue.QueueItem{
		ID:            id,
		AtMS:          qiAtMS,
		WallTimeMS:    qiAtMS,
		EnqueuedAt:    qiAtMS,
		FunctionID:    fnID,
		WorkspaceID:   wsID,
		ScavengeCount: int(scavengeCount),
		Data: queue.Item{
			JobID:       &idCopy,
			WorkspaceID: wsID,
			Kind:        queue.KindFinalize,
			Identifier: state.Identifier{
				RunID:       runID,
				WorkflowID:  fnID,
				WorkspaceID: wsID,
				AccountID:   acctID,
				AppID:       appID,
			},
			Attempt:    int(attempt),
			At:         at,
			EnqueuedAt: enqueuedAt,
		},
	}
	if inProgress && leaseToken != 0 {
		lid := encodeLease(leaseExpiresAtMS, ptr.Slot(), leaseToken, logicalToken)
		qi.LeaseID = &lid
	}
	return qi
}

// GroupIDForItem returns the 16-byte GroupID (RunID) for item.
func GroupIDForItem(item queue.QueueItem) [16]byte {
	return item.Data.Identifier.RunID
}

// EncodeLeaseID packs (expiresAtMS [48b], slot [16b], leaseToken [64b]) into a
// standard 16-byte ulid.ULID so ulid.Time(id.Time()) / id.Timestamp() and
// QueueItem.IsLeased work natively without any extra state.
//
// The 16-bit slot field packed into id[6:8] (derived from PointerKey.Slot()) is
// non-routing; replicated cluster lease RPCs route exclusively via the top
// 20-bit shard ID embedded in leaseToken >> 44.
func EncodeLeaseID(expiresAtMS int64, slot uint16, leaseToken uint64) ulid.ULID {
	var id ulid.ULID
	if expiresAtMS > 0 {
		_ = id.SetTime(uint64(expiresAtMS))
	}
	binary.BigEndian.PutUint16(id[6:8], slot)
	binary.BigEndian.PutUint64(id[8:16], leaseToken)
	return id
}

// DecodeLeaseID unpacks a LeaseID produced by EncodeLeaseID.  only expiresAtMS
// is valid for a lease ID that contains a logical lease token.
// The returned slot field is non-routing; replicated cluster lease RPCs route
// exclusively via leaseToken >> 44.
func DecodeLeaseID(id ulid.ULID) (expiresAtMS int64, slot uint16, leaseToken uint64) {
	expiresAtMS = int64(id.Time())
	slot = binary.BigEndian.Uint16(id[6:8])
	leaseToken = binary.BigEndian.Uint64(id[8:16])
	return expiresAtMS, slot, leaseToken
}

// a lease ID with leaseIDLogicalFlag set contains a stqueue.LogicalLeaseToken
// after its 48-bit expiry, in this layout.
//
//	 1 bit   leaseIDLogicalFlag
//	15 bits  PartitionID
//	20 bits  OwnershipEpoch
//	44 bits  Token, packed as in the lower 44 bits of a wire lease token
//
// a slot is less than stqueue.SlotCount, so the flag is never set in a lease ID
// from EncodeLeaseID.
const (
	leaseIDLogicalFlag  = uint16(1) << 15
	leaseIDMaxPartition = uint64(leaseIDLogicalFlag) - 1
	leaseIDMaxEpoch     = stqueue.MaxLeaseTokenShardID
)

// encodeLease returns the lease ID for a claimed or stored item.  it contains
// logical when logical is set and its fields fit.  the shard ID in leaseToken
// becomes wrong when the partition moves to another shard, so a lease ID with
// only leaseToken cannot extend, ack or requeue after a move.
func encodeLease(expiresAtMS int64, slot uint16, leaseToken uint64, logical stqueue.LogicalLeaseToken) ulid.ULID {
	if !logical.IsValid() || uint64(logical.PartitionID) > leaseIDMaxPartition || uint64(logical.OwnershipEpoch) > leaseIDMaxEpoch {
		return EncodeLeaseID(expiresAtMS, slot, leaseToken)
	}
	var packed uint64
	if seq, ok := stqueue.ParseLocalReplicatedToken(logical.Token); ok {
		packed = uint64(seq)
		if packed > stqueue.LeaseTokenReplicatedSeqMask {
			return EncodeLeaseID(expiresAtMS, slot, leaseToken)
		}
	} else {
		term, seq, _ := stqueue.ParseLocalVolatileToken(logical.Token)
		if seq > stqueue.LeaseTokenVolatileSeqMask {
			return EncodeLeaseID(expiresAtMS, slot, leaseToken)
		}
		packed = stqueue.FormatVolatileLeaseToken(0, term, seq)
	}
	return EncodeLeaseID(
		expiresAtMS,
		leaseIDLogicalFlag|uint16(logical.PartitionID),
		uint64(logical.OwnershipEpoch)<<stqueue.LeaseTokenShardShift|packed,
	)
}

// decodeLease returns the tokens in a lease ID from encodeLease or
// EncodeLeaseID.  logical is zero when the lease ID contains only a shard-prefixed
// token.
func decodeLease(id ulid.ULID) (leaseToken uint64, logical stqueue.LogicalLeaseToken) {
	_, slot, raw := DecodeLeaseID(id)
	if slot&leaseIDLogicalFlag == 0 {
		return raw, stqueue.LogicalLeaseToken{}
	}
	var tok uint64
	var err error
	if stqueue.IsVolatileLeaseToken(raw) {
		tok, err = stqueue.FormatLocalVolatileToken(stqueue.TermTagFromVolatileLeaseToken(raw), raw&stqueue.LeaseTokenVolatileSeqMask)
	} else {
		tok, err = stqueue.FormatLocalReplicatedToken(partition.PartitionSeq(raw & stqueue.LeaseTokenReplicatedSeqMask))
	}
	if err != nil {
		return 0, stqueue.LogicalLeaseToken{}
	}
	return tok, stqueue.LogicalLeaseToken{
		PartitionID:    partition.PartitionID(slot &^ leaseIDLogicalFlag),
		OwnershipEpoch: partition.OwnershipEpoch(raw >> stqueue.LeaseTokenShardShift),
		Token:          tok,
	}
}

// EncodeQueueItem serializes a queue.QueueItem into protobuf wire bytes using
// the canonical queue.QueueItemToProto codec.
func EncodeQueueItem(item queue.QueueItem) ([]byte, error) {
	msg, err := queue.QueueItemToProto(item)
	if err != nil {
		return nil, fmt.Errorf("ssqueue: encode queue item: %w", err)
	}
	raw, err := proto.Marshal(msg)
	if err != nil {
		return nil, fmt.Errorf("ssqueue: marshal queue item proto: %w", err)
	}
	return raw, nil
}

// DecodeQueueItem deserializes protobuf wire bytes into a queue.QueueItem.
func DecodeQueueItem(raw []byte) (queue.QueueItem, error) {
	if len(raw) == 0 {
		return queue.QueueItem{}, fmt.Errorf("ssqueue: empty queue item payload")
	}
	var msg pb.QueueItem
	if err := proto.Unmarshal(raw, &msg); err != nil {
		return queue.QueueItem{}, fmt.Errorf("ssqueue: unmarshal queue item proto: %w", err)
	}
	item, err := queue.QueueItemFromProto(&msg)
	if err != nil {
		return queue.QueueItem{}, fmt.Errorf("ssqueue: decode queue item: %w", err)
	}
	if item.Data.JobID == nil && item.ID != "" {
		id := item.ID
		item.Data.JobID = &id
	}
	return item, nil
}

// DecodeStoredItem decodes a statestore StoredItem snapshot (from Hot, L0,
// Cold, or InProg) into a *queue.QueueItem with authoritative schedule time,
// attempt count, scavenge count, and active lease metadata restored.
func DecodeStoredItem(stored stqueue.StoredItem) (*queue.QueueItem, error) {
	if isFinalizeItem(stored.Flags, stored.Pointer) && len(stored.Payload) == 0 {
		qi := synthesizeFinalizeItem(
			stored.Pointer,
			stored.GroupID,
			stored.ItemID,
			stored.AtMS,
			stored.Attempt,
			stored.ScavengeCount,
			stored.InProgress,
			stored.LeaseToken,
			stored.LogicalToken,
			stored.LeaseExpiresAtMS,
		)
		return &qi, nil
	}
	qi, err := DecodeQueueItem(stored.Payload)
	if err != nil {
		return nil, err
	}
	if qi.ID == "" && len(stored.ItemID) > 0 {
		qi.ID = string(stored.ItemID)
	}
	if qi.Data.JobID == nil && qi.ID != "" {
		id := qi.ID
		qi.Data.JobID = &id
	}
	payloadAtMS := qi.AtMS
	qi.AtMS = stored.AtMS
	if qi.WallTimeMS == 0 || stored.AtMS != payloadAtMS {
		qi.WallTimeMS = stored.AtMS
	}
	qi.Data.At = time.UnixMilli(stored.AtMS)
	if qi.EnqueuedAt > 0 {
		qi.Data.EnqueuedAt = time.UnixMilli(qi.EnqueuedAt)
	}
	qi.Data.Attempt = int(stored.Attempt)
	qi.ScavengeCount = int(stored.ScavengeCount)
	if stored.InProgress && stored.LeaseToken != 0 {
		lid := encodeLease(stored.LeaseExpiresAtMS, stored.Pointer.Slot(), stored.LeaseToken, stored.LogicalToken)
		qi.LeaseID = &lid
	} else {
		qi.LeaseID = nil
	}
	return &qi, nil
}

// DecodeClaimedItem decodes a statestore ClaimedItem into a queue.QueueItem
// with authoritative schedule time, attempt count, scavenge count, and active
// lease metadata restored.
func DecodeClaimedItem(ci stqueue.ClaimedItem) (queue.QueueItem, error) {
	if isFinalizeItem(ci.Flags, ci.Pointer) && len(ci.Payload) == 0 {
		return synthesizeFinalizeItem(
			ci.Pointer,
			ci.GroupID,
			ci.ItemID,
			ci.AtMS,
			ci.Attempt,
			ci.ScavengeCount,
			true,
			ci.LeaseToken,
			ci.LogicalToken,
			ci.LeaseExpiresAtMS,
		), nil
	}
	qi, err := DecodeQueueItem(ci.Payload)
	if err != nil {
		return queue.QueueItem{}, err
	}
	if qi.ID == "" && len(ci.ItemID) > 0 {
		qi.ID = string(ci.ItemID)
	}
	if qi.Data.JobID == nil && qi.ID != "" {
		id := qi.ID
		qi.Data.JobID = &id
	}
	payloadAtMS := qi.AtMS
	qi.AtMS = ci.AtMS
	if qi.WallTimeMS == 0 || ci.AtMS != payloadAtMS {
		qi.WallTimeMS = ci.AtMS
	}
	qi.Data.At = time.UnixMilli(ci.AtMS)
	if qi.EnqueuedAt > 0 {
		qi.Data.EnqueuedAt = time.UnixMilli(qi.EnqueuedAt)
	}
	qi.Data.Attempt = int(ci.Attempt)
	qi.ScavengeCount = int(ci.ScavengeCount)
	if ci.LeaseToken != 0 {
		lid := encodeLease(ci.LeaseExpiresAtMS, ci.Pointer.Slot(), ci.LeaseToken, ci.LogicalToken)
		qi.LeaseID = &lid
	} else {
		qi.LeaseID = nil
	}
	return qi, nil
}

// ConstraintKeysPayload is the compact metadata blob stored in
// stqueue.EnqueueReq.ConstraintKeys alongside each item.
type ConstraintKeysPayload struct {
	ConcurrencyKeys []string                  `json:"ck,omitempty"`
	ThrottleKey     string                    `json:"tk,omitempty"`
	Semaphores      []constraintapi.Semaphore `json:"sem,omitempty"`
}

// EncodeConstraintKeys encodes an item's evaluated flow-control keys into a
// compact byte slice (or nil when the item has no custom keys/semaphores).
func EncodeConstraintKeys(item queue.QueueItem) []byte {
	ccks := item.Data.GetConcurrencyKeys()
	var tk string
	if item.Data.Throttle != nil {
		tk = item.Data.Throttle.Key
	}
	sems := item.Data.Semaphores
	if len(ccks) == 0 && tk == "" && len(sems) == 0 {
		return nil
	}
	p := ConstraintKeysPayload{
		ThrottleKey: tk,
		Semaphores:  sems,
	}
	if len(ccks) > 0 {
		p.ConcurrencyKeys = make([]string, len(ccks))
		for i, c := range ccks {
			p.ConcurrencyKeys[i] = c.Key
		}
	}
	b, _ := json.Marshal(p)
	return b
}
