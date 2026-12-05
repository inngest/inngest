package ssqueue

import (
	"encoding/binary"
	"encoding/json"
	"fmt"
	"sort"
	"strings"

	"github.com/cespare/xxhash/v2"
	"github.com/google/uuid"
	"github.com/inngest/inngest/pkg/constraintapi"
	"github.com/inngest/inngest/pkg/execution/queue"
	stqueue "github.com/inngest/inngest/pkg/statestore/queue"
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

// PointerKeyForItem computes the deterministic statestore PointerKey and
// optional KeySample for observability sketches.
//
// BucketVer is WorkflowVersion. BucketID hashes (isStart, concurrency exprs,
// throttle expr). KeyHash hashes the canonical evaluated concurrency/throttle
// key values so items sharing the same flow-control key bucket together while
// unrelated keys never head-of-line block each other.
func PointerKeyForItem(item queue.QueueItem) (stqueue.PointerKey, []byte) {
	scope := ScopePathForItem(item)
	var bucketVer uint32
	if item.Data.Identifier.WorkflowVersion > 0 {
		bucketVer = uint32(item.Data.Identifier.WorkflowVersion)
	}

	// System queues map to a single bucket per queue name.
	if qn := queueNameForItem(item); qn != "" {
		return stqueue.PointerKey{
			Scope:     scope,
			BucketVer: 0,
			BucketID:  xxhash.Sum64String("system:" + qn),
			KeyHash:   0,
		}, []byte(qn)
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
		if len(ks) > 64 {
			keySample = []byte(ks[:64])
		} else {
			keySample = []byte(ks)
		}
	}

	return stqueue.PointerKey{
		Scope:     scope,
		BucketVer: bucketVer,
		BucketID:  xxhash.Sum64String(bucketBuilder.String()),
		KeyHash:   keyHash,
	}, keySample
}

// GroupIDForItem returns the 16-byte GroupID (RunID) for item.
func GroupIDForItem(item queue.QueueItem) [16]byte {
	return item.Data.Identifier.RunID
}

// EncodeLeaseID packs (expiresAtMS [48b], slot [16b], leaseToken [64b]) into a
// standard 16-byte ulid.ULID so ulid.Time(id.Time()) / id.Timestamp() and
// QueueItem.IsLeased work natively without any extra state.
func EncodeLeaseID(expiresAtMS int64, slot uint16, leaseToken uint64) ulid.ULID {
	var id ulid.ULID
	if expiresAtMS > 0 {
		_ = id.SetTime(uint64(expiresAtMS))
	}
	binary.BigEndian.PutUint16(id[6:8], slot)
	binary.BigEndian.PutUint64(id[8:16], leaseToken)
	return id
}

// DecodeLeaseID unpacks a LeaseID produced by EncodeLeaseID.
func DecodeLeaseID(id ulid.ULID) (expiresAtMS int64, slot uint16, leaseToken uint64) {
	expiresAtMS = int64(id.Time())
	slot = binary.BigEndian.Uint16(id[6:8])
	leaseToken = binary.BigEndian.Uint64(id[8:16])
	return expiresAtMS, slot, leaseToken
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
