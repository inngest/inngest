package cluster

import (
	"errors"
	"fmt"

	"github.com/inngest/inngest/pkg/statestore/wal"
	"github.com/oklog/ulid/v2"
)

// Wire message ID namespaces used by the 4-byte length + 1-byte msgID + payload
// framing protocol across replication, client RPCs, coordinator RPCs, and admin
// control RPCs.
const (
	// Replication & Catchup (1..31).
	MsgReplBatch             uint8 = 1
	MsgReplAck               uint8 = 2
	MsgFenceReq              uint8 = 3
	MsgFenceResp             uint8 = 4
	MsgCatchupStartReq       uint8 = 5
	MsgCatchupStartResp      uint8 = 6
	MsgCatchupLiveBatch      uint8 = 7
	MsgCatchupLiveAck        uint8 = 8
	MsgCatchupBlockChunkReq  uint8 = 9
	MsgCatchupBlockChunkResp uint8 = 10
	MsgCatchupAuxChunkReq    uint8 = 11
	MsgCatchupAuxChunkResp   uint8 = 12
	MsgCatchupDoneReq        uint8 = 13
	MsgCatchupDoneResp       uint8 = 14
	MsgTransferPrepareReq    uint8 = 15
	MsgTransferPrepareResp   uint8 = 16
	MsgIdemTombstoneReq      uint8 = 17
	MsgIdemTombstoneResp     uint8 = 18

	// State Store Client RPCs (32..63).
	MsgCreateRun          uint8 = 32
	MsgLoadMetadata       uint8 = 33
	MsgLoadEvents         uint8 = 34
	MsgLoadSteps          uint8 = 35
	MsgLoadStepInputs     uint8 = 36
	MsgLoadStepsWithIDs   uint8 = 37
	MsgLoadStack          uint8 = 38
	MsgLoadPending        uint8 = 39
	MsgLoadState          uint8 = 40
	MsgLoadExecutionState uint8 = 41
	MsgExists             uint8 = 42
	MsgSaveStep           uint8 = 43
	MsgSavePending        uint8 = 44
	MsgUpdateMetadata     uint8 = 45
	MsgUpdateStack        uint8 = 46
	MsgDeleteRun          uint8 = 47
	MsgMigrateRun         uint8 = 48
	MsgDeferOp            uint8 = 49
	MsgInboxOp            uint8 = 50
	MsgFinalizationClaim  uint8 = 51
	MsgIdemClaim          uint8 = 52
	MsgIdemLookup         uint8 = 53

	// Coordinator & Routing RPCs (64..95).
	MsgReportReq      uint8 = 64
	MsgReportResp     uint8 = 65
	MsgProposeReq     uint8 = 66
	MsgProposeResp    uint8 = 67
	MsgGetTableReq    uint8 = 68
	MsgGetTableResp   uint8 = 69
	MsgWatchTableReq  uint8 = 70
	MsgWatchTableResp uint8 = 71

	// Admin RPCs (96..127).
	MsgAdminSetWALDelay     uint8 = 96
	MsgAdminAddEpoch        uint8 = 97
	MsgAdminTransferPrimary uint8 = 98
	MsgAdminMoveShard       uint8 = 99
	MsgAdminDrainNode       uint8 = 100
)

const (
	// MaxSmallFrameBytes is the threshold separating latency-sensitive small
	// replication frames from bulk frames. Payloads larger than this limit are
	// routed over CallBulk and excluded from follower P99 SLA accounting.
	MaxSmallFrameBytes = 256 << 10

	// DefaultCatchupChunkBytes is the default raw file chunk size (1 MiB) used
	// when copying cold blocks and aux spill segments during catchup.
	DefaultCatchupChunkBytes = 1 << 20
)

var (
	// ErrNotPrimary is returned when an operation requiring an active primary
	// reaches a non-primary, unfenced/closed, or lease-expired replica.
	ErrNotPrimary = errors.New("cluster: not shard primary")
	// ErrWrongShard is returned when a request targets a shard that does not
	// own the given key or is not hosted on the receiving node.
	ErrWrongShard = errors.New("cluster: wrong shard")
	// ErrCatchupStalled is returned when a catchup session stops making
	// progress or overflows its live tail buffer.
	ErrCatchupStalled = errors.New("cluster: catchup stalled")
	// ErrCatchupAborted is returned when an in-progress catchup session is
	// explicitly aborted or cancelled.
	ErrCatchupAborted = errors.New("cluster: catchup aborted")
	// ErrPeerUnavailable is returned when the transport cannot reach a peer.
	ErrPeerUnavailable = errors.New("cluster: peer unavailable")
	// ErrReplicaClosed is returned when a replica has been stopped or closed.
	ErrReplicaClosed = errors.New("cluster: replica closed")
	// ErrTermStale is returned when a replication message carries a term lower
	// than the replica's known term.
	ErrTermStale = errors.New("cluster: stale term")
	// ErrNeedCatchup is returned when a follower cannot apply a batch due to an
	// LSN gap or prefix hash divergence and must run catchup.
	ErrNeedCatchup = errors.New("cluster: follower needs catchup")
	// ErrInvalidMessage is returned when a wire payload fails binary decoding.
	ErrInvalidMessage = errors.New("cluster: invalid wire message")
	// ErrIdemTombstone is returned when an idempotency key has been tombstoned
	// and its original expiration window has not elapsed.
	ErrIdemTombstone = errors.New("cluster: idempotency key tombstoned")
)

// NotPrimaryError provides routing hints when a request reaches a replica that
// is not the open primary for ShardID.
type NotPrimaryError struct {
	ShardID      uint32
	PrimaryNode  string
	PrimaryAddr  string
	Epoch        uint64
	Term         uint64
	TableVersion uint64
	Reason       string
}

func (e *NotPrimaryError) Error() string {
	if e.Reason != "" {
		return fmt.Sprintf("cluster: not primary for shard %d (primary=%q term=%d): %s", e.ShardID, e.PrimaryNode, e.Term, e.Reason)
	}
	return fmt.Sprintf("cluster: not primary for shard %d (primary=%q term=%d)", e.ShardID, e.PrimaryNode, e.Term)
}

func (e *NotPrimaryError) Unwrap() error {
	return ErrNotPrimary
}

// WrongShardError indicates that a request targeted a shard not responsible for
// the requested entity or not hosted on the receiving node.
type WrongShardError struct {
	ShardID         uint32
	ExpectedShardID uint32
	TableVersion    uint64
	Reason          string
}

func (e *WrongShardError) Error() string {
	if e.Reason != "" {
		return fmt.Sprintf("cluster: wrong shard %d (expected=%d table_v=%d): %s", e.ShardID, e.ExpectedShardID, e.TableVersion, e.Reason)
	}
	return fmt.Sprintf("cluster: wrong shard %d (expected=%d table_v=%d)", e.ShardID, e.ExpectedShardID, e.TableVersion)
}

func (e *WrongShardError) Unwrap() error {
	return ErrWrongShard
}

// ReplBatchMsg carries a contiguous batch of WAL records replicated from a
// primary to a follower.
type ReplBatchMsg struct {
	ShardID        uint32
	Epoch          uint64
	Term           uint64
	PrevLSN        uint64
	PrevPrefixHash uint64
	Records        []wal.Record
}

// ReplAckMsg acknowledges a ReplBatchMsg or reports a term/LSN/hash mismatch.
type ReplAckMsg struct {
	ShardID        uint32
	Epoch          uint64
	Term           uint64
	OK             bool
	NeedCatchup    bool
	LastTerm       uint64
	DurableLSN     uint64
	AppliedLSN     uint64
	PrefixHash     uint64
	ApplyLatencyUS uint64
	ErrMsg         string
}

// FenceReqMsg instructs a replica to immediately stop serving writes/reads for
// ShardID and flush its local WAL.
type FenceReqMsg struct {
	ShardID      uint32
	Epoch        uint64
	Term         uint64
	SenderNodeID string
}

// FenceRespMsg reports the durable WAL boundary captured after fencing.
type FenceRespMsg struct {
	ShardID    uint32
	OK         bool
	Term       uint64
	LastLSN    uint64
	PrefixHash uint64
	ErrMsg     string
}

// CatchupBlockInfo describes one pinned cold block file in a catchup snapshot.
type CatchupBlockInfo struct {
	BlockID    uint32
	Filename   string
	Size       int64
	IsJumbo    bool
	BlockEpoch uint32
}

// CatchupAuxInfo describes one pinned aux spill segment file in a catchup
// snapshot.
type CatchupAuxInfo struct {
	Filename string
	Size     int64
	Kind     string
	SegID    uint64
}

// CatchupStartReqMsg initiates a catchup session from a follower to a primary.
// When NeedsFullSnapshot is false and LocalLSN > 0 with a non-zero
// LocalPrefixHash, the primary may satisfy catchup via a fast WAL delta if the
// follower's prefix matches the primary's WAL history.
type CatchupStartReqMsg struct {
	ShardID           uint32
	Epoch             uint64
	Term              uint64
	SessionID         uint64
	FollowerID        string
	FollowerAddr      string
	LocalTerm         uint64
	LocalLSN          uint64
	LocalPrefixHash   uint64
	NeedsFullSnapshot bool
}

// CatchupStartRespMsg returns the pinned snapshot manifest for a catchup
// session, or a fast WAL delta when DeltaMode is true. For idempotency shards
// needing a full snapshot, IdemSnapshot holds the serialized key table.
type CatchupStartRespMsg struct {
	ShardID      uint32
	OK           bool
	SessionID    uint64
	Term         uint64
	SnapLSN      uint64
	PrefixHash   uint64
	ColdBlocks   []CatchupBlockInfo
	AuxSegments  []CatchupAuxInfo
	IdemSnapshot []byte
	ErrMsg       string
	DeltaMode    bool
	DeltaRecords []wal.Record
}

// CatchupLiveBatchMsg streams live mutations with LSN > SnapLSN from the
// primary's DRAM tail into the follower's isolated catchup WAL during transfer.
type CatchupLiveBatchMsg struct {
	ShardID        uint32
	SessionID      uint64
	Term           uint64
	BaseTerm       uint64
	BaseLSN        uint64
	BasePrefixHash uint64
	Records        []wal.Record
}

// CatchupLiveAckMsg acknowledges a streamed live catchup batch.
type CatchupLiveAckMsg struct {
	ShardID   uint32
	SessionID uint64
	OK        bool
	LastLSN   uint64
	ErrMsg    string
}

// CatchupChunkReqMsg requests a raw byte range from a pinned cold block file or
// aux spill segment.
type CatchupChunkReqMsg struct {
	ShardID   uint32
	SessionID uint64
	Filename  string
	Offset    int64
	Length    int32
}

// CatchupChunkRespMsg returns raw bytes for a CatchupChunkReqMsg.
type CatchupChunkRespMsg struct {
	ShardID   uint32
	SessionID uint64
	OK        bool
	Data      []byte
	EOF       bool
	ErrMsg    string
}

// CatchupDoneReqMsg completes or aborts a catchup session on the primary so the
// primary unpins its snapshot and (on success) starts expanding-follower
// replication from AppliedLSN+1.
type CatchupDoneReqMsg struct {
	ShardID    uint32
	SessionID  uint64
	FollowerID string
	AppliedLSN uint64
	Abort      bool
}

// CatchupDoneRespMsg acknowledges CatchupDoneReqMsg.
type CatchupDoneRespMsg struct {
	ShardID   uint32
	SessionID uint64
	OK        bool
	ErrMsg    string
}

// TransferPrepareReqMsg instructs a primary to self-fence and flush all
// in-flight writes to in-sync followers prior to a planned leadership transfer.
type TransferPrepareReqMsg struct {
	ShardID      uint32
	Epoch        uint64
	ExpectedTerm uint64
	TargetNodeID string
}

// TransferPrepareRespMsg reports the exact committed LSN reached by the old
// primary after self-fencing.
type TransferPrepareRespMsg struct {
	ShardID      uint32
	OK           bool
	Term         uint64
	CommittedLSN uint64
	PrefixHash   uint64
	ErrMsg       string
}

// IdemTombstoneReqMsg propagates an idempotency tombstone from a run shard to
// the authoritative idempotency shard.
type IdemTombstoneReqMsg struct {
	ShardID       uint32
	AccountID     string
	IdemKey       string
	RunID         ulid.ULID
	OrigExpiresMS int64
}

// IdemTombstoneRespMsg acknowledges an IdemTombstoneReqMsg.
type IdemTombstoneRespMsg struct {
	ShardID uint32
	OK      bool
	ErrMsg  string
}

// ClientRPCEnvelope is the shared header for state-store client RPC payloads
// (wire IDs 32..63).
type ClientRPCEnvelope struct {
	ShardID      uint32
	TableVersion uint64
	Payload      []byte
}

// AdminSetWALDelayReq carries a live WAL group-commit delay update.
type AdminSetWALDelayReq struct {
	DelayNS int64
}

// AdminTransferPrimaryReq requests a planned primary transfer for a shard.
type AdminTransferPrimaryReq struct {
	ShardID  uint32
	ToNodeID string
}

// AdminMoveShardReq requests a planned RF+1 replica move for a shard.
type AdminMoveShardReq struct {
	ShardID    uint32
	FromNodeID string
	ToNodeID   string
}

// AdminDrainNodeReq toggles drain state for a node.
type AdminDrainNodeReq struct {
	NodeID string
	Drain  bool
}
