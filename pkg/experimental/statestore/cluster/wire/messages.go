package wire

import (
	"errors"
	"fmt"

	"github.com/inngest/inngest/pkg/experimental/statestore/cluster/topology"
	"github.com/inngest/inngest/pkg/experimental/statestore/partition"
	stqueue "github.com/inngest/inngest/pkg/experimental/statestore/queue"
	"github.com/inngest/inngest/pkg/experimental/statestore/shard"
	"github.com/inngest/inngest/pkg/experimental/statestore/wal"
	"github.com/oklog/ulid/v2"
)

// Wire message ID namespaces used by the 4-byte length + 1-byte msgID + payload
// framing protocol across replication, client RPCs, coordinator RPCs, and admin
// control RPCs.
const (
	// Replication & Catchup (1..31).
	MsgReplBatch uint8 = 1
	MsgReplAck   uint8 = 2
	// Wire IDs 3 and 4 are reserved.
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
	// Wire IDs 15 and 16 are reserved.
	MsgIdemTombstoneReq      uint8 = 17
	MsgIdemTombstoneResp     uint8 = 18
	MsgPrimaryShrinkReq      uint8 = 19
	MsgPrimaryShrinkResp     uint8 = 20
	MsgTransferPrimaryReq    uint8 = 21
	MsgTransferPrimaryResp   uint8 = 22
	MsgCatchupDeltaChunkReq  uint8 = 23
	MsgCatchupDeltaChunkResp uint8 = 24
	MsgPartSnapStageReq      uint8 = 25
	MsgPartSnapStageResp     uint8 = 26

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
	MsgKVGet              uint8 = 54
	// Wire ID 55 is MsgIncrementMetadataSize (defined in client_codec.go).
	MsgKVSet        uint8 = 56
	MsgKVDelete     uint8 = 57
	MsgKVExtend     uint8 = 58
	MsgKVListPush   uint8 = 59
	MsgKVListPeek   uint8 = 60
	MsgKVListRemove uint8 = 61
	MsgKVListClear  uint8 = 62
	MsgKVListStat   uint8 = 63

	// Coordinator & Routing RPCs (64..95).
	MsgReportReq               uint8 = 64
	MsgReportResp              uint8 = 65
	MsgProposeReq              uint8 = 66
	MsgProposeResp             uint8 = 67
	MsgGetTableReq             uint8 = 68
	MsgGetTableResp            uint8 = 69
	MsgWatchTableReq           uint8 = 70
	MsgWatchTableResp          uint8 = 71
	MsgLeaderTimeoutShrinkReq  uint8 = 72
	MsgLeaderTimeoutShrinkResp uint8 = 73

	// Admin RPCs (96..127).
	MsgAdminAddEpoch          uint8 = 97
	MsgAdminTransferPrimary   uint8 = 98
	MsgAdminMoveShard         uint8 = 99
	MsgAdminDrainNode         uint8 = 100
	MsgAdminForceRemoveMember uint8 = 101
	MsgAdminForceElect        uint8 = 102
	MsgAdminStatus            uint8 = 103
	MsgAdminDebugRaft         uint8 = 104
	MsgAdminDebugReports      uint8 = 105
	MsgAdminDebugShard        uint8 = 106
	MsgAdminDebugShards       uint8 = 107
	MsgAdminDebugReady        uint8 = 108
	MsgAdminDebugTopK         uint8 = 109
	MsgAdminDebugTenant       uint8 = 110
	MsgAdminRemoveNode        uint8 = 111
	MsgAdminClearNodeDegraded uint8 = 112
	MsgAdminWatchLatency      uint8 = 113
	MsgAdminPrepareRestart    uint8 = 114
	MsgAdminMovePartition     uint8 = 115

	// Extended State Store Client RPCs (128..191) — Queue shard RPCs and
	// extended KV RPCs (KV Range).
	MsgQueueEnqueue           uint8 = 128
	MsgQueueClaimBatch        uint8 = 129
	MsgQueueClaimWork         uint8 = 130
	MsgQueueConfirmLease      uint8 = 131
	MsgQueueExtendLease       uint8 = 132
	MsgQueueAckLease          uint8 = 133
	MsgQueueRequeue           uint8 = 134
	MsgQueueUnclaimAndPark    uint8 = 135
	MsgQueueCommitLease       uint8 = 136
	MsgQueueCancelItem        uint8 = 137
	MsgQueueCancelPointer     uint8 = 138
	MsgQueueCancelGroup       uint8 = 139
	MsgQueueBulkCancel        uint8 = 140
	MsgQueueParkBucket        uint8 = 141
	MsgQueueWakeGroup         uint8 = 142
	MsgQueueScavenge          uint8 = 143
	MsgQueueItemsByGroup      uint8 = 144
	MsgQueueStats             uint8 = 145
	MsgQueueGroupSketches     uint8 = 146
	MsgQueueTelemetrySnapshot uint8 = 147
	MsgQueueClientDeathStats  uint8 = 148
	MsgQueueInspectBucket     uint8 = 149
	MsgQueueInspectItem       uint8 = 150
	MsgQueueSetScopePriority  uint8 = 151
	MsgQueuePauseScope        uint8 = 152
	MsgQueueUnpauseScope      uint8 = 153
	MsgQueueIsScopePaused     uint8 = 154
	MsgQueueGetItem           uint8 = 155
	MsgQueuePeekPointer       uint8 = 156
	MsgQueueScopeStats        uint8 = 157
	MsgQueueListPointers      uint8 = 158
	MsgQueueReadyPointers     uint8 = 159
	MsgQueueMutateItemByID    uint8 = 160
	MsgQueueGetSingleton      uint8 = 161
	MsgQueueReleaseSingleton  uint8 = 162
	MsgQueueInspectRun        uint8 = 163
	MsgQueueConfirmLeaseBatch uint8 = 164
	MsgQueueAckLeaseBatch     uint8 = 165
	MsgQueueClaimWorkNode     uint8 = 166
	MsgKVRange                uint8 = 167
	MsgQueueEnqueueBatch      uint8 = 168
)

const (
	// MinClientMsgID and MaxClientMsgID bound the primary state-store client
	// RPC message ID range (32..63).
	MinClientMsgID uint8 = 32
	MaxClientMsgID uint8 = 63

	// MinExtClientMsgID and MaxExtClientMsgID bound the extended state-store
	// client RPC message ID range (128..191).
	MinExtClientMsgID uint8 = 128
	MaxExtClientMsgID uint8 = 191
)

// IsClientMessageID reports whether msgID belongs to the primary (32..63) or
// extended (128..191) state-store client RPC namespace.
func IsClientMessageID(msgID uint8) bool {
	return (msgID >= MinClientMsgID && msgID <= MaxClientMsgID) ||
		(msgID >= MinExtClientMsgID && msgID <= MaxExtClientMsgID)
}

const (
	// MaxSmallFrameBytes is the threshold separating latency-sensitive small
	// replication frames from bulk frames. Payloads larger than this limit are
	// routed over CallBulk and excluded from follower P99 SLA accounting.
	MaxSmallFrameBytes = 256 << 10

	// DefaultCatchupChunkBytes is the default raw file chunk size (1 MiB) used
	// when copying cold blocks and aux spill segments during catchup.
	DefaultCatchupChunkBytes = 1 << 20

	// MaxCatchupDeltaChunkBytes caps the maximum encoded WAL delta chunk size
	// (16 MiB) exchanged during catchup delta streaming.
	MaxCatchupDeltaChunkBytes = 16 << 20

	// ReplRecordHeaderBytes is the fixed per-record wire header size (33 bytes)
	// in a replicated WAL batch (Type(1) + ShardID(4) + Term(8) + LSN(8) +
	// PrefixHash(8) + PayloadLen(4)).
	ReplRecordHeaderBytes = 33

	// MaxEnqueueBatchItems bounds the number of items in a single
	// MsgQueueEnqueueBatch request, matching stqueue.MaxLeaseBatchItems.
	MaxEnqueueBatchItems = 512
)

// IdemClaimStatus reports the outcome of a Claim or Lookup against an
// IdemStore.
type IdemClaimStatus uint8

const (
	IdemClaimNotFound  IdemClaimStatus = 0
	IdemClaimCreated   IdemClaimStatus = 1
	IdemClaimExists    IdemClaimStatus = 2
	IdemClaimTombstone IdemClaimStatus = 3
)

var (
	// ErrWrongShard is returned when a request targets a shard that does not
	// own the given key or is not hosted on the receiving node.
	ErrWrongShard = errors.New("cluster: wrong shard")
	// ErrCatchupStalled is returned when a catchup session stops making
	// progress or overflows its live tail buffer.
	ErrCatchupStalled = errors.New("cluster: catchup stalled")
	// ErrCatchupAborted is returned when an in-progress catchup session is
	// explicitly aborted or cancelled.
	ErrCatchupAborted = errors.New("cluster: catchup aborted")
	// ErrSnapshotUnsupported is returned when a full catchup runs on a shard
	// store that is not a FileSnapshotStore and not an IdemStore.
	ErrSnapshotUnsupported = errors.New("cluster: shard store has no full snapshot")
	// ErrSnapshotEngineMismatch is returned when the snapshot of the primary
	// has a different engine tag from the local store.
	ErrSnapshotEngineMismatch = errors.New("cluster: snapshot engine tag mismatch")
	// ErrPeerUnavailable is returned when the transport cannot reach a peer.
	ErrPeerUnavailable = errors.New("cluster: peer unavailable")
	// ErrReplicaClosed is returned when a replica has been stopped or closed.
	ErrReplicaClosed = errors.New("cluster: replica closed")
	// ErrNeedCatchup is returned when a follower cannot apply a batch due to an
	// LSN gap or prefix hash divergence and must run catchup.
	ErrNeedCatchup = errors.New("cluster: follower needs catchup")
	// ErrInvalidMessage is returned when a wire payload fails binary decoding.
	ErrInvalidMessage = errors.New("cluster: invalid wire message")
	// ErrIdemTombstone is returned when an idempotency key has been tombstoned
	// and its original expiration window has not elapsed.
	ErrIdemTombstone = errors.New("cluster: idempotency key tombstoned")
	// ErrIdemOverlayFull is returned by foreground Claim calls when a
	// Pebble-backed IdemStore's in-memory write overlay reaches its hard item
	// cap (e.g. while Pebble flushing is stalled) so Go heap growth remains
	// strictly bounded.
	ErrIdemOverlayFull = errors.New("cluster: idem overlay full")
	// ErrTransferInProgress is returned when a primary transfer is requested
	// for a shard that already has an active planned leadership transfer.
	ErrTransferInProgress = errors.New("cluster: primary transfer already in progress")
	// ErrPartitionMoved is returned when a partition has migrated to a different
	// replication group or higher OwnershipEpoch.
	ErrPartitionMoved = errors.New("cluster: partition moved")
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
	return topology.ErrNotPrimary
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

// PartitionMovedError provides routing hints when a partition has moved to a
// new owner group or higher OwnershipEpoch.
type PartitionMovedError struct {
	PartitionID    partition.PartitionID
	OwnerGroupID   uint32
	OwnershipEpoch partition.OwnershipEpoch
	PrimaryAddr    string
}

func (e *PartitionMovedError) Error() string {
	return fmt.Sprintf("cluster: partition %d moved to group %d epoch %d (primary=%q)",
		e.PartitionID, e.OwnerGroupID, e.OwnershipEpoch, e.PrimaryAddr)
}

func (e *PartitionMovedError) Unwrap() error {
	return ErrPartitionMoved
}

// LogAnchor identifies one durable WAL position (LSN, Term, PrefixHash) used
// during in-band follower suffix truncation to locate the highest common
// ancestor with a new primary.
type LogAnchor struct {
	LSN        uint64
	Term       uint64
	PrefixHash uint64
}

// ReplBatchMsg carries a contiguous batch of WAL records replicated from a
// primary to a follower, piggybacking the leader's committed LSN watermark and
// optional in-band suffix truncation target.
type ReplBatchMsg struct {
	ShardID            uint32
	Epoch              uint64
	Term               uint64
	PrevLSN            uint64
	PrevPrefixHash     uint64
	LeaderCommittedLSN uint64
	TruncateToLSN      uint64
	TruncateToTerm     uint64
	TruncateToHash     uint64
	Records            []wal.Record
	// Pipelined marks a non-head batch dispatched while an earlier batch for the
	// same (shard, peer) is already in flight. Followers treat reorder wait
	// timeouts on pipelined batches as retryable (NeedCatchup: false) so delayed
	// or overlay-rejected predecessors never latch f.needsCatchup.
	Pipelined bool
}

// ReplAckMsg acknowledges a ReplBatchMsg or reports a term/LSN/hash mismatch
// (including recent durable anchors for in-band suffix truncation).
type ReplAckMsg struct {
	ShardID            uint32
	Epoch              uint64
	Term               uint64
	OK                 bool
	NeedCatchup        bool
	NeedTruncate       bool
	LastTerm           uint64
	DurableLSN         uint64
	AppliedLSN         uint64
	PrefixHash         uint64
	ApplyLatencyUS     uint64
	QueueWaitLatencyUS uint64
	ErrMsg             string
	BootID             string
	Anchors            []LogAnchor
	OverloadReason     shard.OverloadReason
}

// CatchupBlockInfo describes one pinned cold block file in a catchup snapshot.
type CatchupBlockInfo struct {
	BlockID    uint32
	Filename   string
	Size       int64
	Checksum   uint32 // Castagnoli CRC32C of the file contents
	IsJumbo    bool
	BlockEpoch uint32
}

// CatchupAuxInfo describes one pinned secondary-family snapshot file (such as
// QueueGroup's coldlog/Pebble files) in a catchup snapshot.
type CatchupAuxInfo struct {
	Filename string
	Size     int64
	Checksum uint32 // Castagnoli CRC32C of the file contents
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
	// SkipLiveStream requests a copy-only prewarm snapshot pin without
	// attaching a live Tail subscriber. Used after a live-buffer overflow on a
	// slow link so bulk immutable snapshot files (such as Pebble SSTs) can
	// transfer without overflowing the live buffer before the final live round.
	SkipLiveStream bool
	// PacePrewarm requests write pacing during a SkipLiveStream
	// prewarm pass (used after an unpaced prewarm round was not enough to
	// shrink the delta below the live-buffer window).
	PacePrewarm bool
	// SupportsDeltaStream lets the primary send the delta in separate
	// replies.  an older follower expects all records in the start reply.
	SupportsDeltaStream bool
	// HasLocalData reports whether the follower currently holds local shard
	// data of its own that a full snapshot install would wipe. A follower
	// without local data is always admitted immediately; a follower with local
	// data is subject to the primary-side full-snapshot wipe admission limit.
	HasLocalData bool
}

// CatchupStartRespMsg returns the pinned snapshot manifest for a catchup
// session, or a fast WAL delta when DeltaMode is true. EngineTag is the
// SnapshotEngineTag of the primary's FileSnapshotStore (empty in delta mode).
type CatchupStartRespMsg struct {
	ShardID            uint32
	OK                 bool
	SessionID          uint64
	Term               uint64
	SnapLSN            uint64
	PrefixHash         uint64
	EngineTag          string
	ColdBlocks         []CatchupBlockInfo
	AuxSegments        []CatchupAuxInfo
	ErrMsg             string
	DeltaMode          bool
	DeltaRecords       []wal.Record
	SnapshotInstanceID uint64
	// DeltaStream requires the follower to pull records through SnapLSN
	// before it replays live records.
	DeltaStream bool
}

// CatchupDeltaChunkReqMsg requests records starting at FromLSN.
// PrevPrefixHash identifies the history through the preceding LSN.
type CatchupDeltaChunkReqMsg struct {
	ShardID        uint32
	SessionID      uint64
	FollowerID     string
	Term           uint64
	FromLSN        uint64
	PrevPrefixHash uint64
}

// CatchupDeltaChunkRespMsg ends the delta at the SnapLSN in the start
// reply.  NeedSnapshot tells the follower to retry with a full snapshot.
type CatchupDeltaChunkRespMsg struct {
	ShardID      uint32
	SessionID    uint64
	Term         uint64
	OK           bool
	Records      []wal.Record
	EOF          bool
	NeedSnapshot bool
	ErrMsg       string
}

// CatchupLiveBatchMsg streams live mutations with LSN > SnapLSN from the
// primary's DRAM tail into the follower's isolated catchup WAL during transfer.
type CatchupLiveBatchMsg struct {
	ShardID            uint32
	SessionID          uint64
	Term               uint64
	BaseTerm           uint64
	BaseLSN            uint64
	BasePrefixHash     uint64
	LeaderCommittedLSN uint64
	Records            []wal.Record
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
	ShardID        uint32
	SessionID      uint64
	FollowerID     string
	FollowerBootID string
	AppliedLSN     uint64
	Abort          bool
}

// CatchupDoneRespMsg acknowledges CatchupDoneReqMsg.
type CatchupDoneRespMsg struct {
	ShardID   uint32
	SessionID uint64
	OK        bool
	ErrMsg    string
}

// TransferPrimaryReqMsg instructs a shard primary to execute a primary-owned
// planned leadership transfer to TargetNodeID at ExpectedTerm.
type TransferPrimaryReqMsg struct {
	ShardID      uint32
	ExpectedTerm uint64
	TargetNodeID string
}

// TransferPrimaryRespMsg reports the outcome of a TransferPrimaryReqMsg.
type TransferPrimaryRespMsg struct {
	ShardID uint32
	OK      bool
	Err     WireError
}

// PrimaryShrinkReqMsg asks the live shard primary to propose CmdShrinkInSync
// for TargetNodeID during a planned RF+1 replica move.
type PrimaryShrinkReqMsg struct {
	ShardID       uint32
	ExpectedTerm  uint64
	ExpectedEpoch uint64
	TargetNodeID  string
}

// PrimaryShrinkRespMsg acknowledges a PrimaryShrinkReqMsg.
type PrimaryShrinkRespMsg struct {
	ShardID uint32
	OK      bool
	Err     WireError
}

// LeaderTimeoutShrinkReqMsg forwards a primary-initiated hard AckTimeout
// shrink proposal to the active coordinator leader so Controller.ProposeTimeoutShrink
// enforces quiet-primary and RF=1 circuit-breaker guards uniformly across all
// storage nodes.
type LeaderTimeoutShrinkReqMsg struct {
	ShardID        uint32
	FollowerID     string
	ProposerNodeID string
	ProposerBootID string
	ExpectedTerm   uint64
	ExpectedEpoch  uint64
}

// LeaderTimeoutShrinkRespMsg acknowledges a LeaderTimeoutShrinkReqMsg.
type LeaderTimeoutShrinkRespMsg struct {
	ShardID uint32
	OK      bool
	Err     WireError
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
// (wire IDs 32..63 and 128..191).
type ClientRPCEnvelope struct {
	ShardID      uint32
	TableVersion uint64
	Payload      []byte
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

// AdminForceRemoveMemberReq requests an operator-forced removal of NodeID from
// ShardID's InSync set without live primary participation.
type AdminForceRemoveMemberReq struct {
	ShardID uint32
	NodeID  string
}

// AdminForceElectReq requests an operator-forced primary election of a
// non-removed replica with InSync reset to [CandidateNodeID]. Unless
// AllowDataLoss is true, CandidateNodeID must belong to InSync or
// PreBarrierInSync.
type AdminForceElectReq struct {
	ShardID         uint32
	CandidateNodeID string
	AllowDataLoss   bool
}

// AdminRemoveNodeReq requests marking an empty node as removed in the routing
// table via CmdRemoveNode.
type AdminRemoveNodeReq struct {
	NodeID string
}

// AdminClearNodeDegradedReq requests clearing the Degraded flag for a node
// in the routing table (idempotent; preserves Drain and DrainBootID).
type AdminClearNodeDegradedReq struct {
	NodeID string
}

// AdminMovePartitionReq requests initiating a live migration of PartitionID to
// TargetGroupID via Controller.StartPartitionMove.
type AdminMovePartitionReq struct {
	PartitionID   partition.PartitionID
	TargetGroupID uint32
}

// AdminMovePartitionResp reports the outcome of MsgAdminMovePartition.
type AdminMovePartitionResp struct {
	Err WireError
}

// EncodeAdminMovePartitionReq encodes AdminMovePartitionReq.
func EncodeAdminMovePartitionReq(req AdminMovePartitionReq) []byte {
	w := NewBinWriter(12)
	w.PutUint64(uint64(req.PartitionID))
	w.PutUint32(req.TargetGroupID)
	return w.Buf
}

// DecodeAdminMovePartitionReq decodes AdminMovePartitionReq.
func DecodeAdminMovePartitionReq(b []byte) (AdminMovePartitionReq, error) {
	r := NewBinReader(b)
	var req AdminMovePartitionReq
	partID, err := r.GetUint64()
	if err != nil {
		return req, err
	}
	req.PartitionID = partition.PartitionID(partID)
	if req.TargetGroupID, err = r.GetUint32(); err != nil {
		return req, err
	}
	if err := r.CheckDone(); err != nil {
		return req, err
	}
	return req, nil
}

// EncodeAdminMovePartitionResp encodes AdminMovePartitionResp.
func EncodeAdminMovePartitionResp(resp AdminMovePartitionResp) []byte {
	w := NewBinWriter(32)
	w.PutWireError(resp.Err)
	return w.Buf
}

// DecodeAdminMovePartitionResp decodes AdminMovePartitionResp.
func DecodeAdminMovePartitionResp(b []byte) (AdminMovePartitionResp, error) {
	r := NewBinReader(b)
	var resp AdminMovePartitionResp
	var err error
	if resp.Err, err = r.GetWireError(); err != nil {
		return resp, err
	}
	if err := r.CheckDone(); err != nil {
		return resp, err
	}
	return resp, nil
}

// QueueEnqueueBatchReq is the wire request payload for MsgQueueEnqueueBatch.
type QueueEnqueueBatchReq struct {
	Header ClientHeader
	Items  []stqueue.EnqueueReq
}

// QueueEnqueueBatchItemResp reports the per-item outcome for one entry in a
// MsgQueueEnqueueBatch response, preserving ItemIDHash and ExistingGroupID on
// duplicate rejections to match QueueEnqueueResp.
type QueueEnqueueBatchItemResp struct {
	Err             WireError
	LSN             uint64
	ItemIDHash      stqueue.ItemKey
	ExistingGroupID [16]byte
}

// QueueEnqueueBatchResp is the wire response payload for MsgQueueEnqueueBatch.
// When Err.Code == WireErrNone, Results carries one per-item response for each
// request item in input order.
type QueueEnqueueBatchResp struct {
	Err     WireError
	Results []QueueEnqueueBatchItemResp
}

// QueueEnqueueBatchItemResult reports the per-item outcome returned by
// Client.QueueEnqueueBatch. When Err is nil, Resp carries the committed LSN and
// ItemIDHash. On duplicate rejections, Resp still carries ItemIDHash (and
// ExistingGroupID on stqueue.ErrDuplicateItem).
type QueueEnqueueBatchItemResult struct {
	Resp stqueue.EnqueueResp
	Err  error
}
