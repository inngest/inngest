package cluster

import (
	"context"
	"encoding/binary"
	"errors"
	"fmt"
	"hash/crc32"
	"io"
	"log/slog"
	"maps"
	"math"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/cockroachdb/pebble/v2"
	"github.com/cockroachdb/pebble/v2/vfs"
	"github.com/inngest/inngest/pkg/experimental/statestore"
	"github.com/inngest/inngest/pkg/experimental/statestore/coldlog"
	"github.com/inngest/inngest/pkg/experimental/statestore/internal/lockrank"
	"github.com/inngest/inngest/pkg/experimental/statestore/internal/pebblesnap"
	"github.com/inngest/inngest/pkg/experimental/statestore/internal/storemetrics"
	"github.com/inngest/inngest/pkg/experimental/statestore/outbox"
	"github.com/inngest/inngest/pkg/experimental/statestore/partition"
	"github.com/inngest/inngest/pkg/experimental/statestore/pebblepool"
	stqueue "github.com/inngest/inngest/pkg/experimental/statestore/queue"
	"github.com/inngest/inngest/pkg/experimental/statestore/queue/coldstore"
	queueengine "github.com/inngest/inngest/pkg/experimental/statestore/queue/engine"
	"github.com/inngest/inngest/pkg/experimental/statestore/record/engine"
	"github.com/inngest/inngest/pkg/experimental/statestore/shard"
	"github.com/inngest/inngest/pkg/experimental/statestore/sys"
	"github.com/inngest/inngest/pkg/experimental/statestore/wal"
)

const (
	defaultQueueGroupReclaimTimeout = 10 * time.Second
	defaultQueueGroupOverlayBytes   = 64 << 20
	defaultQueueColdScrubInterval   = 30 * time.Second
	qGroupCkptMetaFileName          = "qgroup_ckpt.bin"
	qGroupCkptMetaMagic             = uint32(0x5147434B) // "QGCK"
	qGroupCkptMetaHeaderSize        = 4 + 8 + 8 + 8 + 4
	qGroupCkptMetaSize              = coldlog.PageSize
)

var qGroupCkptTmpSeq atomic.Uint64

// ReadyHubSink adapts *queueengine.ReadyHub to queueengine.ReadySink.
type ReadyHubSink struct {
	Hub *queueengine.ReadyHub
}

func (s ReadyHubSink) OnPointerReady(ptr stqueue.PointerKey, minAtMS int64, count int64) {
	if s.Hub != nil {
		s.Hub.OnPointerReady(ptr, minAtMS, count)
	}
}

func (s ReadyHubSink) OnPointerEmpty(ptr stqueue.PointerKey) {
	if s.Hub != nil {
		s.Hub.OnPointerEmpty(ptr)
	}
}

func (s ReadyHubSink) OnPointerParked(ptr stqueue.PointerKey, wakeAtMS int64) {
	if s.Hub != nil {
		s.Hub.OnPointerParked(ptr, wakeAtMS)
	}
}

func (s ReadyHubSink) OnPointerUnparked(ptr stqueue.PointerKey, minAtMS int64, count int64) {
	if s.Hub != nil && count > 0 {
		s.Hub.OnPointerReady(ptr, minAtMS, count)
	}
}

func (s ReadyHubSink) OnPointerEvent(ev stqueue.ReadyEvent) {
	if s.Hub == nil {
		return
	}
	switch ev.Kind {
	case stqueue.ReadyEventEmpty, stqueue.ReadyEventParked,
		stqueue.ReadyEventScopePaused, stqueue.ReadyEventScopeUnpaused:
		s.Hub.OnReadyEvent(ev)
	case stqueue.ReadyEventReady:
		if ev.Count <= 0 && !ev.AwaitingConfirm {
			return
		}
		s.Hub.OnReadyEvent(ev)
	}
}

func (s ReadyHubSink) OnScopePriorityChanged(level uint8, scopeID [16]byte, ptr stqueue.PointerKey) {
	if s.Hub != nil {
		s.Hub.OnScopePriorityChanged(level, scopeID, ptr)
	}
}

var _ queueengine.ReadyScopeControlSink = ReadyHubSink{}

// QueueGroupConfig configures a multi-partition QueueGroup backed by a shared
// pebblepool.DB (ClassQueue) or pebblepool.MemDB, per-partition coldlog.Store
// and coldstore.Store, queueengine.Partition engines, and one shard.Runtime writing
// wal.RecPartitionBatch records.
type QueueGroupConfig struct {
	GroupID          uint32
	NodeID           string
	Clock            sys.Clock
	WALCoord         *wal.NodeWALCoordinator
	WAL              *wal.WAL
	DirtySet         *shard.DirtySet
	PebbleDB         *pebblepool.DB
	MemDB            *pebblepool.MemDB
	PebbleFS         vfs.FS
	SnapshotDir      string
	MetaFS           sys.FileStore
	Logger           *slog.Logger
	StartFenced      bool
	InitialRole      queueengine.Role
	CommitTracking   bool
	DeferEngineApply bool

	// ColdLog storage: provide ColdLogDir for OS-backed per-partition
	// <ColdLogDir>/part-%d/ directories, or ColdLogFSFactory for SimFS tests.
	ColdLogDir       string
	ColdLogFSFactory func(partID partition.PartitionID) (sys.FileStore, error)
	ColdLogRemoveFS  func(partID partition.PartitionID) error

	// Shared per-node/per-group resource pools and tuning knobs.
	ArenaBudget             *queueengine.ElasticArenaBudget
	ArenaMaxBytes           int64
	ReadBufferPool          *coldlog.ReadBufferPool
	ColdLogIOPool           *sys.IOPool
	ColdLogSharedFDCache    *coldlog.SharedFDCache
	ColdLogSegmentSize      uint64
	ColdLogFlushBytes       int
	ColdLogDisableAdvise    bool
	ColdLogScrubInterval    time.Duration
	ColdLogScrubBudgetBytes int64

	ColdStoreSpillPoolMaxBytes     int64
	ColdStoreSpillPoolBudget       *atomic.Int64
	ColdStoreSpillPoolNodeMaxBytes int64
	ColdStoreSpillChunkBytes       int
	ColdStoreDirectColdLeadMS      int64
	ColdStoreMaxSegmentsPerSST     int
	ColdStoreMaxSSTDueSpanMS       int64

	HotHeadMaxItems         int
	DirectColdLeadMS        int64
	MaxParkTTLMS            int64
	DefaultProvisionalTTLMS int64
	DefaultLeaseTTLMS       int64
	ScavengeDropLimit       uint32

	ReadyHub          *queueengine.ReadyHub
	ReadyHubOpts      *queueengine.ReadyHubOptions
	ReadySink         queueengine.ReadySink
	OnLifecycleChange func()
	OnParkExpiredLag  func(lagMS int64)

	OverlayBytes         int64
	OverlayPressureBytes int64
	OnOverlayPressure    func()
	OutboxRegistry       *outbox.DestRegistry
}

type qPartReadToken struct {
	epoch    partition.OwnershipEpoch
	stateGen uint64
}

type qGroupApplyKind uint8

const (
	qApplyKindQueue qGroupApplyKind = iota + 1
	qApplyKindOutbox
	qApplyKindControl
)

type queueGroupApplyEntry struct {
	lsn              uint64
	partID           partition.PartitionID
	kind             qGroupApplyKind
	skip             bool
	ctrl             qPartControlOp
	env              partition.MutationEnvelope
	lastPartSeq      partition.PartitionSeq
	payloadBytes     int32
	fromPrimaryQueue bool
	memCommitted     bool
}

type stagedItem struct {
	key   stqueue.ItemKey
	entry stagedItemKeyEntry
}

type stagedItemKeyEntry struct {
	lsn           uint64
	resetGen      uint64
	groupID       [16]byte
	mustWaitApply bool
}

type queueGroupPartition struct {
	partID       partition.PartitionID
	group        *QueueGroup
	pebbleHandle *pebblepool.PartitionHandle
	memHandle    *pebblepool.MemPartitionHandle
	coldIndex    coldstore.IndexBackend
	partFS       sys.FileStore
	coldFS       *coldReadCountingFS
	coldLog      *coldlog.Store
	coldStore    *coldstore.Store
	qv2          *queueengine.Partition

	// stageMu serializes primary sequence allocation and WAL staging on this
	// partition so PartitionSeq allocation stays contiguous across queue ops
	// and outbox ops. Never acquired by Staging.Apply, AdvanceCommit, or Truncate.
	// Released before Runtime.Finish in both stageDeferredQueueOps and
	// stagePrimaryQueueEnvelope so concurrent writes pipeline.
	stageMu lockrank.Mutex[lockrank.QueueGroupPartStage]

	// gcMu serializes per-partition coldstore maintenance GC and pending SST
	// flushes against live partition move and catchup snapshot cuts so GC cannot
	// relocate or recycle sealed segments between SealAll/NewSnapshot and
	// BeginMovePin/BeginPinSnapshot.
	gcMu lockrank.Mutex[lockrank.QueueGroupPartGC]

	// coldGCDirty is set whenever queue envelopes apply or cold segments are
	// sealed so HasMaintenanceWork keeps driving RunColdGC until all dead,
	// sparse, or lazy-canceled sealed segments drain without spinning when idle.
	coldGCDirty atomic.Bool

	// pendingColdCancelSeq records the highest PartitionSeq of a CancelGroup,
	// BulkCancel, or CancelPointer envelope applied to this partition. Because
	// those scope cancels add only 1 entry to PendingCutSize and defer descriptor
	// ColdCount reconciliation until Checkpoint, a partition with
	// pendingColdCancelSeq > CheckpointSeq and sealed segments qualifies for a
	// rate-limited per-partition pre-GC checkpoint (at most once per
	// defaultPreGCCancelCheckpointCooldown).
	pendingColdCancelSeq    atomic.Uint64
	hasPreGCCancelCkpt      atomic.Bool
	lastPreGCCancelCkptMono atomic.Int64

	// outboxMu guards outboxStaging and outboxStagedResetGen. Leaf lock; never
	// held across WAL or Pebble I/O.
	outboxMu             lockrank.Mutex[lockrank.QueueGroupOutbox]
	outboxStaging        *outbox.StagingQueue
	outboxStagedResetGen uint64

	// qidPtrMu caches bidirectional QueueID <-> PointerKey mappings populated
	// from ReadySink and SyncReadyHub, plus the paginated due-cold scan cursor,
	// so incremental due-cold promotion resolves due QueueIDs in O(1) without
	// walking all live pointers or starving pointers past a single batch limit.
	// Strict leaf lock.
	qidPtrMu             sync.RWMutex
	qidToPtr             map[uint64]stqueue.PointerKey
	ptrToQID             map[stqueue.PointerKey]uint64
	coldPromoteHasCursor bool
	coldPromoteCursorAt  int64
	coldPromoteCursorQID uint64
	rotateColdHasCursor  bool
	rotateColdCursorAt   int64
	rotateColdCursorQID  uint64
	rotateHotNextStripe  uint32

	// stagedKeysMu tracks ItemKeys and PointerKeys staged in deferred-apply
	// envelopes (Enqueue, EnqueueBatch, and outbox OpKindEnqueue) so duplicate
	// retries and provisional ClaimBatch on the same pointer see committed
	// deferred enqueues without forcing flushes for unrelated pointers.
	stagedKeysMu          sync.Mutex
	stagedItemsByLSN      stagedKeys[stagedItem]
	stagedPtrsByLSN       stagedKeys[stagedPointer]
	stagedItemKeys        map[stqueue.ItemKey]stagedItemKeyEntry
	stagedPtrLSN          map[stqueue.PointerKey]pointerLSNs
	poppedAppliedLSN      uint64
	stagedTruncGen        uint64
	stagedClearGen        uint64
	activeStagedTruncGens []uint64
	stagedTruncHistory    []stagedTruncRecord
	maxStagedPtrLSN       atomic.Uint64

	// ckptFileMu is a pure leaf I/O mutex serializing writes to qgroup_ckpt.bin
	// for this partition so concurrent Checkpoint() and ApplyPersisted() calls
	// never race on temp files or regress qgroup_ckpt.bin backwards.
	ckptFileMu         sync.Mutex
	lastWrittenCkptLSN uint64
	lastWrittenCkptSeq partition.PartitionSeq
	// ckptMetaExists is true when qgroup_ckpt.bin is in partFS.  its LSN can
	// still be zero.  buildPartitionEngines sets it again from the directory.
	ckptMetaExists bool

	// Per-partition ClaimWork replay cache (standalone leaf locks;
	// never held across QueueGroup, queuev2, or ReadyHub locks).
	claimReplay   *queueengine.ClaimWorkReplayCache
	claimReplayMu sync.RWMutex

	// partWakeMu guards partWakeCh, closed and replaced whenever this partition
	// becomes ready, frozen, reclaimed, activated, or deactivated. Leaf lock.
	partWakeMu sync.Mutex
	partWakeCh chan struct{}

	// mu guards partition lifecycle, fencing, epoch, watermarks, and migration state.
	// Lock hierarchy: QueueGroupMu -> QueueGroupPartMu.
	// Never held across WAL I/O, Pebble I/O, or queuev2 calls.
	mu lockrank.RWMutex[lockrank.QueueGroupPartMu]

	localEpoch       partition.OwnershipEpoch
	epochControlLSN  uint64
	active           bool
	cpActivatedEpoch partition.OwnershipEpoch
	reclaimFencing   bool
	reclaimed        bool

	freezeFencing    bool
	freezeInProgress bool
	frozen           bool
	frozenEpoch      partition.OwnershipEpoch
	frozenAtSeq      partition.PartitionSeq

	snapInstalled    bool
	snapEpoch        partition.OwnershipEpoch
	snapSeq          partition.PartitionSeq
	stagingTargetGen uint64
	snapDigest       uint64
	coldLogDigest    uint64
	recovering       bool

	// Watermarks guarded by mu.
	lastStagedPartSeq         partition.PartitionSeq
	committedSeq              partition.PartitionSeq
	appliedPartSeq            partition.PartitionSeq
	qv2SeqFloor               partition.PartitionSeq
	ckptGroupLSN              uint64
	ckptPartSeq               partition.PartitionSeq
	lastAppliedGroupLSN       uint64
	minUncheckpointedGroupLSN uint64

	inFlightWrites int
	writeDrainCh   chan struct{}

	retired  atomic.Bool
	stateGen atomic.Uint64

	// Periodic runtime replica digest emission state (lock-free atomics for
	// O(1) idle checks in runQueueGroupLeaderTick).
	lastDigestEmitMS            atomic.Int64
	lastEmittedDigestAppliedSeq atomic.Uint64
}

func (p *queueGroupPartition) beginWrite(reqEpoch partition.OwnershipEpoch) error {
	p.mu.Lock()
	defer p.mu.Unlock()
	if p.reclaimed || p.reclaimFencing {
		return ErrPartReclaimed
	}
	if p.freezeFencing || p.frozen {
		return ErrPartFrozen
	}
	if !p.active || !p.localEpoch.Valid() {
		return ErrPartFutureEpoch
	}
	if err := mapPartEpochErr(partition.ValidateOwner(reqEpoch, p.localEpoch)); err != nil {
		return err
	}
	if p.cpActivatedEpoch < p.localEpoch {
		return ErrPartFutureEpoch
	}
	p.inFlightWrites++
	return nil
}

func (p *queueGroupPartition) endWrite() {
	p.mu.Lock()
	p.inFlightWrites--
	if p.inFlightWrites <= 0 {
		p.inFlightWrites = 0
		if p.writeDrainCh != nil {
			close(p.writeDrainCh)
			p.writeDrainCh = nil
		}
	}
	p.mu.Unlock()
}

func (p *queueGroupPartition) waitInFlightWritesContext(ctx context.Context) error {
	for {
		p.mu.Lock()
		if p.inFlightWrites <= 0 {
			p.mu.Unlock()
			return nil
		}
		if p.writeDrainCh == nil {
			p.writeDrainCh = make(chan struct{})
		}
		ch := p.writeDrainCh
		p.mu.Unlock()
		select {
		case <-ch:
		case <-ctx.Done():
			return contextCauseOrErr(ctx)
		}
	}
}

func (p *queueGroupPartition) lookupStagedItemKey(itemKey stqueue.ItemKey) (stagedItemKeyEntry, bool) {
	p.stagedKeysMu.Lock()
	ent, ok := p.stagedItemKeys[itemKey]
	p.stagedKeysMu.Unlock()
	return ent, ok
}

func (p *queueGroupPartition) lookupAnyStagedItemKey(itemKeys []stqueue.ItemKey) (stagedItemKeyEntry, bool) {
	if len(itemKeys) == 0 {
		return stagedItemKeyEntry{}, false
	}
	p.stagedKeysMu.Lock()
	if len(p.stagedItemKeys) == 0 {
		p.stagedKeysMu.Unlock()
		return stagedItemKeyEntry{}, false
	}
	for _, ik := range itemKeys {
		if ent, ok := p.stagedItemKeys[ik]; ok {
			p.stagedKeysMu.Unlock()
			return ent, true
		}
	}
	p.stagedKeysMu.Unlock()
	return stagedItemKeyEntry{}, false
}

func (p *queueGroupPartition) findMatchingStagedItemKey(itemKeys []stqueue.ItemKey, lsn, resetGen uint64) (stqueue.ItemKey, [16]byte, bool) {
	if len(itemKeys) == 0 {
		return stqueue.ItemKey{}, [16]byte{}, false
	}
	p.stagedKeysMu.Lock()
	if len(p.stagedItemKeys) == 0 {
		p.stagedKeysMu.Unlock()
		return stqueue.ItemKey{}, [16]byte{}, false
	}
	for _, ik := range itemKeys {
		if ent, ok := p.stagedItemKeys[ik]; ok && ent.lsn == lsn && ent.resetGen == resetGen {
			p.stagedKeysMu.Unlock()
			return ik, ent.groupID, true
		}
	}
	p.stagedKeysMu.Unlock()
	return stqueue.ItemKey{}, [16]byte{}, false
}

func (p *queueGroupPartition) recordStagedItemKeyLocked(itemKey stqueue.ItemKey, groupID [16]byte, lsn, resetGen uint64, mustWaitApply bool) {
	if p.stagedItemKeys == nil {
		p.stagedItemKeys = make(map[stqueue.ItemKey]stagedItemKeyEntry)
	}
	entry := stagedItemKeyEntry{
		lsn:           lsn,
		resetGen:      resetGen,
		groupID:       groupID,
		mustWaitApply: mustWaitApply,
	}
	p.stagedItemsByLSN.add(lsn, stagedItem{itemKey, entry})
	if p.stagedItemKeys[itemKey].lsn <= lsn {
		p.stagedItemKeys[itemKey] = entry
	}
}

func (p *queueGroupPartition) recordStagedItemKey(itemKey stqueue.ItemKey, groupID [16]byte, lsn, resetGen uint64, mustWaitApply bool) {
	p.stagedKeysMu.Lock()
	p.recordStagedItemKeyLocked(itemKey, groupID, lsn, resetGen, mustWaitApply)
	p.stagedKeysMu.Unlock()
}

type stagedPointer struct {
	key        stqueue.PointerKey
	sequential bool
}

type pointerLSNs struct {
	latest, sequential uint64
}

func (p *queueGroupPartition) recordStagedPointerLSNLocked(ptr stqueue.PointerKey, lsn uint64, sequential bool) {
	if p.stagedPtrLSN == nil {
		p.stagedPtrLSN = make(map[stqueue.PointerKey]pointerLSNs)
	}
	cur := p.stagedPtrLSN[ptr]
	if lsn != cur.latest || (sequential && lsn != cur.sequential) {
		p.stagedPtrsByLSN.add(lsn, stagedPointer{ptr, sequential})
		cur.latest = max(lsn, cur.latest)
		if sequential {
			cur.sequential = max(lsn, cur.sequential)
		}
		p.stagedPtrLSN[ptr] = cur
	}
	if lsn > p.maxStagedPtrLSN.Load() {
		p.maxStagedPtrLSN.Store(lsn)
	}
}

func (p *queueGroupPartition) recordStagedPointerLSN(ptr stqueue.PointerKey, lsn uint64, sequential bool) {
	p.stagedKeysMu.Lock()
	p.recordStagedPointerLSNLocked(ptr, lsn, sequential)
	p.stagedKeysMu.Unlock()
}

type stagedTruncRecord struct {
	gen     uint64
	keepLSN uint64
}

// beginStagedRecord captures stagedTruncGen while the caller is inside
// onStaged (under shard.Runtime stageMu.RLock) and registers an active
// publisher so truncations occurring before recordStaged* completes are
// retained exactly without lossy overflow folding.
func (p *queueGroupPartition) beginStagedRecord() uint64 {
	p.stagedKeysMu.Lock()
	gen := p.stagedTruncGen
	p.activeStagedTruncGens = append(p.activeStagedTruncGens, gen)
	p.stagedKeysMu.Unlock()
	return gen
}

func (p *queueGroupPartition) endStagedRecordLocked(truncGen uint64) {
	for i := len(p.activeStagedTruncGens) - 1; i >= 0; i-- {
		if p.activeStagedTruncGens[i] == truncGen {
			last := len(p.activeStagedTruncGens) - 1
			p.activeStagedTruncGens[i] = p.activeStagedTruncGens[last]
			p.activeStagedTruncGens = p.activeStagedTruncGens[:last]
			break
		}
	}
	p.pruneStagedTruncHistoryLocked()
}

func (p *queueGroupPartition) endStagedRecord(truncGen uint64) {
	p.stagedKeysMu.Lock()
	p.endStagedRecordLocked(truncGen)
	p.stagedKeysMu.Unlock()
}

func (p *queueGroupPartition) pruneStagedTruncHistoryLocked() {
	if len(p.activeStagedTruncGens) == 0 {
		if len(p.stagedTruncHistory) > 0 {
			p.stagedTruncHistory = p.stagedTruncHistory[:0]
		}
		return
	}
	minActive := p.activeStagedTruncGens[0]
	for _, g := range p.activeStagedTruncGens[1:] {
		if g < minActive {
			minActive = g
		}
	}
	drop := 0
	for drop < len(p.stagedTruncHistory) && p.stagedTruncHistory[drop].gen <= minActive {
		drop++
	}
	if drop > 0 {
		n := copy(p.stagedTruncHistory, p.stagedTruncHistory[drop:])
		p.stagedTruncHistory = p.stagedTruncHistory[:n]
	}
}

func (p *queueGroupPartition) appendStagedTruncLocked(keepLSN uint64) {
	if len(p.activeStagedTruncGens) == 0 {
		if len(p.stagedTruncHistory) > 0 {
			p.stagedTruncHistory = p.stagedTruncHistory[:0]
		}
		return
	}
	p.stagedTruncHistory = append(p.stagedTruncHistory, stagedTruncRecord{
		gen:     p.stagedTruncGen,
		keepLSN: keepLSN,
	})
	p.pruneStagedTruncHistoryLocked()
}

func (p *queueGroupPartition) lsnTruncatedSinceLocked(truncGen, lsn uint64) bool {
	if truncGen < p.stagedClearGen {
		return true
	}
	if p.stagedTruncGen == truncGen {
		return false
	}
	for _, rec := range p.stagedTruncHistory {
		if rec.gen > truncGen && rec.keepLSN < lsn {
			return true
		}
	}
	return false
}

// recordStagedEnqueueOps records all item keys and pointers for one deferred
// enqueue envelope under a single stagedKeysMu hold outside g.stageOrderMu,
// unregistering the publisher token obtained from beginStagedRecord.
// If apply or truncate already passed lsn before stagedKeysMu was acquired,
// the batch is skipped so stale entries never leak, while LSNs that survived a
// partial Truncate(keepLSN >= lsn) are still recorded.
func (p *queueGroupPartition) recordStagedEnqueueOps(ops []queueengine.WALOp, lsn, resetGen, truncGen uint64) {
	p.stagedKeysMu.Lock()
	defer func() {
		p.endStagedRecordLocked(truncGen)
		p.stagedKeysMu.Unlock()
	}()
	if p.lsnTruncatedSinceLocked(truncGen, lsn) || lsn <= p.poppedAppliedLSN {
		return
	}
	for i := range ops {
		op := &ops[i]
		if op.Kind == queueengine.OpEnqueue {
			p.recordStagedItemKeyLocked(op.ItemKey, op.GroupID, lsn, resetGen, false)
			p.recordStagedPointerLSNLocked(op.Pointer, lsn, op.Sequential)
		} else if op.Kind == queueengine.OpEnqueueBatch {
			for j := range op.Items {
				ch := &op.Items[j]
				p.recordStagedItemKeyLocked(ch.ItemKey, ch.GroupID, lsn, resetGen, false)
				p.recordStagedPointerLSNLocked(ch.Pointer, lsn, ch.Sequential)
			}
		}
	}
}

type stagedPrimaryEnqueueItem struct {
	itemKey    stqueue.ItemKey
	groupID    [16]byte
	pointer    stqueue.PointerKey
	sequential bool
}

func extractStagedPrimaryItems(env partition.MutationEnvelope) []stagedPrimaryEnqueueItem {
	var items []stagedPrimaryEnqueueItem
	queueengine.ForEachStagedEnqueue(env, func(op *queueengine.WALOp) {
		items = append(items, stagedPrimaryEnqueueItem{
			itemKey:    op.ItemKey,
			groupID:    op.GroupID,
			pointer:    op.Pointer,
			sequential: op.Sequential,
		})
	})
	return items
}

func (p *queueGroupPartition) recordStagedPrimaryItems(items []stagedPrimaryEnqueueItem, lsn, resetGen, truncGen uint64) {
	if len(items) == 0 {
		p.endStagedRecord(truncGen)
		return
	}
	p.stagedKeysMu.Lock()
	defer func() {
		p.endStagedRecordLocked(truncGen)
		p.stagedKeysMu.Unlock()
	}()
	if p.lsnTruncatedSinceLocked(truncGen, lsn) || lsn <= p.poppedAppliedLSN {
		return
	}
	for i := range items {
		op := &items[i]
		p.recordStagedItemKeyLocked(op.itemKey, op.groupID, lsn, resetGen, true)
		if op.sequential {
			p.recordStagedPointerLSNLocked(op.pointer, lsn, true)
		}
	}
}

func (p *queueGroupPartition) pendingPointer(ptr stqueue.PointerKey, appliedLSN uint64) pointerLSNs {
	if appliedLSN >= p.maxStagedPtrLSN.Load() {
		return pointerLSNs{}
	}
	p.stagedKeysMu.Lock()
	lsns := p.stagedPtrLSN[ptr]
	p.stagedKeysMu.Unlock()
	return lsns
}

func (p *queueGroupPartition) hasPendingStagedPointer(ptr stqueue.PointerKey, appliedLSN uint64) bool {
	return p.pendingPointer(ptr, appliedLSN).latest > appliedLSN
}

type stagedKey[K comparable] struct {
	lsn   uint64
	value K
}

type stagedKeys[K comparable] []stagedKey[K]

func (q *stagedKeys[K]) add(lsn uint64, value K) {
	i := len(*q)
	for i > 0 && (*q)[i-1].lsn > lsn {
		i--
	}
	*q = slices.Insert(*q, i, stagedKey[K]{lsn, value})
}

func (q *stagedKeys[K]) truncateAfter(lsn uint64) {
	for len(*q) > 0 && (*q)[len(*q)-1].lsn > lsn {
		*q = (*q)[:len(*q)-1]
	}
}

func (q *stagedKeys[K]) compact() {
	s := *q
	if len(s) > 0 && cap(s) >= 256 && len(s)*4 <= cap(s) {
		compacted := make(stagedKeys[K], len(s))
		copy(compacted, s)
		*q = compacted
	}
}

func (p *queueGroupPartition) popStagedItemKeysThrough(appliedLSN uint64) {
	p.stagedKeysMu.Lock()
	if appliedLSN > p.poppedAppliedLSN {
		p.poppedAppliedLSN = appliedLSN
	}
	// a later record can reuse the same key.  applying the older record
	// must leave the later duplicate and claim checks in place.
	for len(p.stagedItemsByLSN) > 0 && p.stagedItemsByLSN[0].lsn <= appliedLSN {
		e := p.stagedItemsByLSN[0]
		p.stagedItemsByLSN = p.stagedItemsByLSN[1:]
		if p.stagedItemKeys[e.value.key].lsn == e.lsn {
			delete(p.stagedItemKeys, e.value.key)
		}
	}
	for len(p.stagedPtrsByLSN) > 0 && p.stagedPtrsByLSN[0].lsn <= appliedLSN {
		e := p.stagedPtrsByLSN[0]
		p.stagedPtrsByLSN = p.stagedPtrsByLSN[1:]
		if p.stagedPtrLSN[e.value.key].latest == e.lsn {
			delete(p.stagedPtrLSN, e.value.key)
		}
	}
	if len(p.stagedItemsByLSN) == 0 {
		p.stagedItemsByLSN = nil
		if len(p.stagedItemKeys) == 0 {
			p.stagedItemKeys = nil
		}
	} else {
		p.stagedItemsByLSN.compact()
	}
	if len(p.stagedPtrLSN) == 0 {
		p.stagedPtrsByLSN = nil
		p.stagedPtrLSN = nil
		p.maxStagedPtrLSN.Store(0)
	} else {
		p.stagedPtrsByLSN.compact()
	}
	p.stagedKeysMu.Unlock()
}

func (p *queueGroupPartition) truncateStagedItemKeysAfter(keepLSN uint64) {
	p.stagedKeysMu.Lock()
	p.stagedTruncGen++
	p.appendStagedTruncLocked(keepLSN)
	if p.poppedAppliedLSN > keepLSN {
		p.poppedAppliedLSN = keepLSN
	}
	p.stagedItemsByLSN.truncateAfter(keepLSN)
	p.stagedPtrsByLSN.truncateAfter(keepLSN)
	// the truncated record can shadow an older unapplied record.
	// restore its group, reset generation and pointer before releasing the lock.
	if len(p.stagedItemsByLSN) == 0 {
		p.stagedItemsByLSN = nil
		p.stagedItemKeys = nil
	} else {
		p.stagedItemsByLSN.compact()
		clear(p.stagedItemKeys)
		if p.stagedItemKeys == nil {
			p.stagedItemKeys = make(map[stqueue.ItemKey]stagedItemKeyEntry, len(p.stagedItemsByLSN))
		}
		for _, e := range p.stagedItemsByLSN {
			p.stagedItemKeys[e.value.key] = e.value.entry
		}
	}
	var maxPtr uint64
	if len(p.stagedPtrsByLSN) == 0 {
		p.stagedPtrsByLSN = nil
		p.stagedPtrLSN = nil
	} else {
		p.stagedPtrsByLSN.compact()
		clear(p.stagedPtrLSN)
		if p.stagedPtrLSN == nil {
			p.stagedPtrLSN = make(map[stqueue.PointerKey]pointerLSNs, len(p.stagedPtrsByLSN))
		}
		for _, e := range p.stagedPtrsByLSN {
			cur := p.stagedPtrLSN[e.value.key]
			cur.latest = e.lsn
			if e.value.sequential {
				cur.sequential = e.lsn
			}
			p.stagedPtrLSN[e.value.key] = cur
			maxPtr = e.lsn
		}
	}
	p.maxStagedPtrLSN.Store(maxPtr)
	p.stagedKeysMu.Unlock()
}

func (p *queueGroupPartition) clearStagedItemKeys() {
	p.stagedKeysMu.Lock()
	p.stagedTruncGen++
	p.stagedClearGen = p.stagedTruncGen
	p.stagedTruncHistory = p.stagedTruncHistory[:0]
	p.poppedAppliedLSN = 0
	p.stagedItemsByLSN = nil
	p.stagedPtrsByLSN = nil
	p.stagedItemKeys = nil
	p.stagedPtrLSN = nil
	p.maxStagedPtrLSN.Store(0)
	p.stagedKeysMu.Unlock()
}

// CheckReadStillValid verifies that this partition was not frozen, reclaimed,
// deactivated, or epoch-bumped while a linearizable read was executing.
func (p *queueGroupPartition) CheckReadStillValid(tok qPartReadToken) error {
	if p == nil {
		return ErrPartNotFound
	}
	p.mu.RLock()
	defer p.mu.RUnlock()
	if p.reclaimed || p.reclaimFencing {
		return ErrPartReclaimed
	}
	if p.freezeFencing || p.frozen {
		return ErrPartFrozen
	}
	if !p.active || !p.localEpoch.Valid() || p.cpActivatedEpoch < p.localEpoch {
		return ErrPartFutureEpoch
	}
	if p.localEpoch != tok.epoch || p.stateGen.Load() != tok.stateGen {
		return ErrPartStaleEpoch
	}
	return nil
}

func (p *queueGroupPartition) poolMeta() pebblepool.PartitionMeta {
	if p.pebbleHandle != nil {
		return p.pebbleHandle.Meta()
	}
	if p.memHandle != nil {
		return p.memHandle.Meta()
	}
	return pebblepool.PartitionMeta{}
}

func (p *queueGroupPartition) applyPoolDataMeta(meta pebblepool.PartitionMeta, groupLSN uint64) error {
	if p.pebbleHandle != nil {
		return p.pebbleHandle.Apply(nil, meta, groupLSN)
	}
	if p.memHandle != nil {
		return p.memHandle.Apply(nil, meta, groupLSN)
	}
	return engine.ErrEngineClosed
}

func (p *queueGroupPartition) applyPoolMeta(meta pebblepool.PartitionMeta, groupLSN uint64) error {
	if p.pebbleHandle != nil {
		return p.pebbleHandle.ApplyControlMeta(meta, groupLSN)
	}
	if p.memHandle != nil {
		return p.memHandle.ApplyControlMeta(meta, groupLSN)
	}
	return engine.ErrEngineClosed
}

func (p *queueGroupPartition) currentLastSeq() partition.PartitionSeq {
	p.mu.RLock()
	seq := max(p.lastStagedPartSeq, max(p.committedSeq, p.appliedPartSeq))
	p.mu.RUnlock()
	if p.qv2 != nil {
		if qs := max(p.qv2.StagedSeq(), p.qv2.AppliedSeq()); qs > seq {
			seq = qs
		}
	}
	return seq
}

func (p *queueGroupPartition) durableAppliedSeq() partition.PartitionSeq {
	p.mu.RLock()
	seq := max(p.appliedPartSeq, p.ckptPartSeq)
	p.mu.RUnlock()
	if p.qv2 != nil {
		if qs := p.qv2.AppliedSeq(); qs > seq {
			seq = qs
		}
	}
	return seq
}

func (p *queueGroupPartition) durableCheckpointSeq() partition.PartitionSeq {
	p.mu.RLock()
	seq := p.ckptPartSeq
	p.mu.RUnlock()
	if p.qv2 != nil {
		if qs := p.qv2.CheckpointSeq(); qs > seq {
			seq = qs
		}
	}
	return seq
}

// syncQv2SeqLocked ensures p.qv2's internal PartitionSeq sequencer is at least
// p.lastStagedPartSeq in O(1) time before calling a Primary queuev2 command.
// Caller must hold p.stageMu.
func (p *queueGroupPartition) syncQv2SeqLocked() error {
	if p.qv2 == nil {
		return engine.ErrEngineClosed
	}
	p.mu.RLock()
	target := p.lastStagedPartSeq
	floor := p.qv2SeqFloor
	p.mu.RUnlock()
	if target <= floor {
		return nil
	}
	p.qv2.AdvanceSeqFloor(target)
	p.mu.Lock()
	if target > p.qv2SeqFloor {
		p.qv2SeqFloor = target
	}
	p.mu.Unlock()
	return nil
}

func (p *queueGroupPartition) noteUncheckpointedGroupLSN(lsn uint64) {
	if lsn == 0 {
		return
	}
	p.mu.Lock()
	if lsn > p.lastAppliedGroupLSN {
		p.lastAppliedGroupLSN = lsn
	}
	if p.minUncheckpointedGroupLSN == 0 || lsn < p.minUncheckpointedGroupLSN {
		p.minUncheckpointedGroupLSN = lsn
	}
	p.mu.Unlock()
}

func (p *queueGroupPartition) closeHandles() {
	p.closeHandlesWithColdLog(true)
}

func (p *queueGroupPartition) closeHandlesWithColdLog(closeColdLog bool) {
	p.retired.Store(true)
	// Drain any in-flight writeCkptMeta / raiseCkptMeta call before closing
	// handles or allowing a staged partition import or reclaim to swap/remove
	// this partition's coldlog directory.
	p.ckptFileMu.Lock()
	p.ckptFileMu.Unlock()
	p.clearClaimReplay()
	p.resetQueueIDPointerCache()
	p.signalWake()
	if p.group != nil && p.group.readyHub != nil {
		p.group.readyHub.WakeAll()
	}
	if p.qv2 != nil {
		_ = p.qv2.Close()
	}
	if p.coldStore != nil {
		_ = p.coldStore.Close()
	}
	if closeColdLog && p.coldLog != nil {
		if p.group != nil {
			p.group.unregisterColdFS(p.coldLog)
		}
		_ = p.coldLog.Close()
	}
	if p.pebbleHandle != nil {
		_ = p.pebbleHandle.Close()
	}
	if p.memHandle != nil {
		_ = p.memHandle.Close()
	}
}

// QueueGroup hosts 0..N logical Queue v2 partitions owned by (or staging on)
// one physical PacificA replication group (GroupID == ShardID) backed by a
// shared pebblepool.DB (ClassQueue) or pebblepool.MemDB, per-partition coldlog
// and coldstore, and one shard.Runtime.
type QueueGroup struct {
	cfg              QueueGroupConfig
	groupID          uint32
	nodeID           string
	clock            sys.Clock
	logger           *slog.Logger
	walCoord         *wal.NodeWALCoordinator
	wal              *wal.WAL
	pebbleDB         *pebblepool.DB
	memDB            *pebblepool.MemDB
	markerMgr        *pebblesnap.Manager
	metaFS           sys.FileStore
	deferEngineApply bool

	arenaBudget  *queueengine.ElasticArenaBudget
	readPool     *coldlog.ReadBufferPool
	readyHub     *queueengine.ReadyHub
	ownsReadyHub bool
	readySink    queueengine.ReadySink
	outboxReg    *outbox.DestRegistry

	overlayBytes         int64
	overlayBytesOverride atomic.Int64
	maxOverlayBytes      atomic.Int64

	roleMu      sync.Mutex
	role        atomic.Uint32
	primaryChMu sync.Mutex
	primaryCh   chan struct{}

	// readyPublishMu serializes ReadyHub + ptrToPart publishing against
	// role-stepdown, reset, and partition eviction. Ranked strictly below
	// QueueGroupMu and strictly above QueueGroupPartMu, QueueReadyBudget, and
	// QueueReady; NEVER held across WithEngine, RuntimeApply, QueueGroupMu,
	// QueueCommit, QueueStripe, or p.qv2 calls.
	readyPublishMu lockrank.Mutex[lockrank.QueueGroupReadyPublish]

	// ptrPartMu guards ptrToPart, a lightweight routing hint from PointerKey
	// to owning PartitionID for ReadyHub-backed ClaimWork. Strict leaf lock.
	ptrPartMu sync.RWMutex
	ptrToPart map[stqueue.PointerKey]partition.PartitionID

	// nonceFlightMu deduplicates concurrent ClaimWorkAnyPartition calls carrying
	// the same (OwnerID, Seq) nonce across partitions. Leaf lock.
	nonceFlightMu sync.Mutex
	nonceFlight   map[queueengine.ClaimWorkNonceKey]chan struct{}

	// rotateProbeTrigger dispatches async rotating overflow probes when ReadyHub
	// is saturated; rotateProbeCursor rotates partition scan order across ticks.
	rotateProbeTrigger atomic.Pointer[func(nowMS, lookaheadMS int64)]
	rotateProbeCursor  atomic.Uint64
	rotateProbesTotal  atomic.Uint64

	// leaderMaintCursor rotates per-partition leader maintenance traversal
	// (scavenge + park expiry) across 50ms ticks so no partition starves under
	// shard-wide expiry budgets.
	leaderMaintCursor              atomic.Uint64
	parkExpiryBudgetExhaustedTotal atomic.Uint64

	// syncHubMu serializes SyncReadyHub passes; readyNotifyGen bumps on live
	// OnPointerReady notifications so SyncReadyHub never drops concurrent enqueues.
	syncHubMu         sync.Mutex
	readyNotifyGen    atomic.Uint64
	syncReadyHubCalls atomic.Uint64

	// pendingCutCheckpointThreshold overrides the default 64,000 PendingCutSize
	// early-checkpoint threshold in tests when > 0.
	pendingCutCheckpointThreshold int

	unflushedControlLSN atomic.Uint64

	rt         *shard.Runtime
	engAdapter *queueGroupEngine
	staging    *queueGroupStaging

	// snapImportMu serializes group catchup snapshot exports (RLock in
	// PinSnapshotWithHandle) against live partition snapshot imports (Lock in
	// InstallPartitionSnapshotChunk / StagePartitionSnapshotChunk) strictly
	// above QueueColdGate/QueueCommit and RuntimeApplyState.
	snapImportMu lockrank.RWMutex[lockrank.QueueGroupSnapImport]

	// mu guards partitions, reclaimedBelow, cpActivatedEpochs, cpKnownEpochs, and partOpLocks.
	// Never held across QueueCommit, Pebble, coldlog, or WAL I/O.
	mu                lockrank.RWMutex[lockrank.QueueGroupMu]
	partitions        map[partition.PartitionID]*queueGroupPartition
	priorityParts     atomic.Pointer[[]*queueengine.Partition]
	reclaimedBelow    map[partition.PartitionID]partition.OwnershipEpoch
	cpActivatedEpochs map[partition.PartitionID]partition.OwnershipEpoch
	cpKnownEpochs     map[partition.PartitionID]partition.OwnershipEpoch
	partOpLocks       map[partition.PartitionID]*sync.Mutex
	knownColdLogParts map[partition.PartitionID]struct{}
	openingParts      map[partition.PartitionID]int
	removingPartDirs  map[partition.PartitionID]chan struct{}
	coldFSByStore     map[*coldlog.Store]*coldReadCountingFS
	reclaimDirSeq     atomic.Uint64

	// stageOrderMu serializes primary rt.Stage + enqueueApplyEntry across
	// sibling partitions so applyQueue stays in strict ascending GroupLSN order.
	// Lock order: QueueGroupStageOrder -> RuntimeStage.
	stageOrderMu lockrank.Mutex[lockrank.QueueGroupStageOrder]

	// controlApplyMu serializes applyCommittedControlUpTo so concurrent
	// AdvanceCommit (under RuntimeStage) and Apply (under RuntimeApply) callers
	// execute in-memory control transitions in strict ascending GroupLSN order.
	// Lock order: RuntimeApply / RuntimeStage -> QueueGroupControlApply -> QueueGroupApplyQ -> QueueGroupMu -> QueueGroupPartMu.
	controlApplyMu lockrank.Mutex[lockrank.QueueGroupControlApply]

	// applyQMu guards applyQueue, applyQueueBytes, pendingApplyByPart, and lastStagedLSN.
	applyQMu           lockrank.Mutex[lockrank.QueueGroupApplyQ]
	applyQueue         []queueGroupApplyEntry
	applyQueueBytes    int64
	pendingApplyByPart map[partition.PartitionID]int
	lastStagedLSN      uint64

	appliedGroupLSN    atomic.Uint64
	committedLSN       atomic.Uint64
	persistedCommitLSN atomic.Uint64
	stagingInFlightLSN atomic.Uint64

	// applyNotifyMu guards applyNotifyCh, closed and replaced whenever
	// appliedGroupLSN advances or apply state changes so waitApplied and
	// FlushPendingUpToContext wake immediately without blocking on Runtime.applyCond.
	applyNotifyMu sync.Mutex
	applyNotifyCh chan struct{}

	// persistCommitMu coalesces concurrent FlushWAL + PersistCommit calls across
	// waitApplied and FlushPendingUpToContext waiters onto one single-flight sync.
	persistCommitMu     sync.Mutex
	persistCommitFlight *qGroupPersistFlight

	// Group-level catchup snapshot state.
	snap      qGroupSnapState
	memSnapMu sync.Mutex

	// Per-partition live migration session state.
	partMigMu         lockrank.Mutex[lockrank.QueueGroupPartMig]
	snapIDSalt        uint64
	nextPartSnapID    uint64
	partSnapReads     map[uint64]*qPartSnapReadSession
	partSnapInstalls  map[qPartSnapInstallKey]*qPartSnapInstallBuffer
	partSnapCompleted map[qPartSnapInstallKey]qPartSnapCompletedRecord
	partStagingGen    map[partition.PartitionID]uint64

	hookMu                          sync.Mutex
	repHook                         engine.ReplicationHook
	readCommitWaiter                engine.ReadCommitWaiter
	beforeApplyHook                 atomic.Pointer[func()]
	afterApplyHook                  atomic.Pointer[func()]
	beforeGroupSnapPhase0PartHook   atomic.Pointer[func(partID partition.PartitionID)]
	beforeGroupSnapExportScanHook   atomic.Pointer[func()]
	beforePartImportFinishHook      atomic.Pointer[func() error]
	beforeDeferredColdLogRemoveHook atomic.Pointer[func(partID partition.PartitionID)]

	statsMu            sync.Mutex
	lastApplyErr       error
	applyErrors        atomic.Uint64
	flushErrors        atomic.Uint64
	lastApplyMsg       atomic.Pointer[string]
	lastFlushMsg       atomic.Pointer[string]
	applyErrWarn       storemetrics.WarnLimiter
	flushErrWarn       storemetrics.WarnLimiter
	coldReadsTotal     atomic.Uint64
	coldReadBytesTotal atomic.Uint64
	claimReads         coldlog.ReadCounter
	relocationReads    coldlog.ReadCounter
	transferReads      coldlog.ReadCounter
	coldHalted         atomic.Bool
	coldHaltErr        atomic.Pointer[string]

	// Slow-tick budgeted coldlog segment scrubbing state.
	scrubPartCursor  atomic.Uint64
	lastScrubMono    atomic.Int64
	scrubInterval    time.Duration
	scrubBudgetBytes int64

	// Lightweight atomic stage-timing diagnostics for primary staging paths.
	stageMuWaitNS      atomic.Uint64
	stageMuHoldNS      atomic.Uint64
	prevalidateNS      atomic.Uint64
	stageOrderMuWaitNS atomic.Uint64
	stageWALNS         atomic.Uint64
	stageOpsCount      atomic.Uint64
}

// QueueGroupStageTiming summarizes cumulative stage-path timing counters in
// nanoseconds for diagnosing staging lock contention.
type QueueGroupStageTiming struct {
	StageMuWaitNS      uint64
	StageMuHoldNS      uint64
	PrevalidateNS      uint64
	StageOrderMuWaitNS uint64
	StageWALNS         uint64
	StageOpsCount      uint64
}

// StageTimingSnapshot returns the cumulative stage-timing counters on this group.
func (g *QueueGroup) StageTimingSnapshot() QueueGroupStageTiming {
	if g == nil {
		return QueueGroupStageTiming{}
	}
	return QueueGroupStageTiming{
		StageMuWaitNS:      g.stageMuWaitNS.Load(),
		StageMuHoldNS:      g.stageMuHoldNS.Load(),
		PrevalidateNS:      g.prevalidateNS.Load(),
		StageOrderMuWaitNS: g.stageOrderMuWaitNS.Load(),
		StageWALNS:         g.stageWALNS.Load(),
		StageOpsCount:      g.stageOpsCount.Load(),
	}
}

// ResetStageTiming zeros the stage-timing diagnostic counters.
func (g *QueueGroup) ResetStageTiming() {
	if g == nil {
		return
	}
	g.stageMuWaitNS.Store(0)
	g.stageMuHoldNS.Store(0)
	g.prevalidateNS.Store(0)
	g.stageOrderMuWaitNS.Store(0)
	g.stageWALNS.Store(0)
	g.stageOpsCount.Store(0)
}

var (
	_ shardStore                  = (*QueueGroup)(nil)
	_ followerStore               = (*QueueGroup)(nil)
	_ stagedFollowerStore         = (*QueueGroup)(nil)
	_ commitTrackedStore          = (*QueueGroup)(nil)
	_ contextFlushPendingStore    = (*QueueGroup)(nil)
	_ healthCheckStore            = (*QueueGroup)(nil)
	_ reclaimableStore            = (*QueueGroup)(nil)
	_ contextReclaimableStore     = (*QueueGroup)(nil)
	_ stuckFencedEscalatableStore = (*QueueGroup)(nil)
	_ deferredApplyShard          = (*QueueGroup)(nil)
	_ io.Closer                   = (*QueueGroup)(nil)
	_ FileSnapshotStore           = (*QueueGroup)(nil)
)

// OpenQueueGroup opens a multi-partition QueueGroup backed by cfg.PebbleDB or
// cfg.MemDB and per-partition coldlog stores.
func OpenQueueGroup(cfg QueueGroupConfig) (*QueueGroup, error) {
	if cfg.PebbleDB == nil && cfg.MemDB == nil {
		return nil, fmt.Errorf("cluster: QueueGroupConfig requires PebbleDB or MemDB: %w", statestore.ErrInvalidArg)
	}
	if cfg.ColdLogDir == "" && cfg.ColdLogFSFactory == nil {
		return nil, fmt.Errorf("cluster: QueueGroupConfig requires ColdLogDir or ColdLogFSFactory: %w", statestore.ErrInvalidArg)
	}
	if cfg.OverlayBytes < 0 || cfg.OverlayPressureBytes < 0 {
		return nil, fmt.Errorf("cluster: QueueGroupConfig sizes must be non-negative: %w", statestore.ErrInvalidArg)
	}
	clk := cfg.Clock
	if clk == nil {
		clk = sys.NewRealClock()
	}
	w := shard.ResolveWAL(cfg.WAL, cfg.WALCoord)
	overlayLimit := cfg.OverlayBytes
	if overlayLimit == 0 {
		overlayLimit = defaultQueueGroupOverlayBytes
	}
	pressureBytes := cfg.OverlayPressureBytes
	if pressureBytes == 0 {
		pressureBytes = overlayLimit / 2
	}

	var markerMgr *pebblesnap.Manager
	if cfg.PebbleDB != nil && cfg.SnapshotDir != "" {
		pfs := cfg.PebbleFS
		if pfs == nil {
			pfs = vfs.Default
		}
		var err error
		markerMgr, err = pebblesnap.NewManagerWithLogger(cfg.SnapshotDir, pfs, cfg.Logger)
		if err != nil {
			return nil, fmt.Errorf("cluster: QueueGroup marker manager: %w", err)
		}
	}

	readyHub := cfg.ReadyHub
	ownsReadyHub := false
	if readyHub == nil {
		if cfg.ReadyHubOpts != nil {
			opts := *cfg.ReadyHubOpts
			if opts.Clock == nil {
				opts.Clock = clk
			}
			readyHub = queueengine.NewReadyHubWithOptions(opts)
		} else {
			readyHub = queueengine.NewReadyHub(clk, 0, 0)
		}
		ownsReadyHub = true
	}
	readySink := cfg.ReadySink
	if readySink == nil && readyHub != nil {
		readySink = ReadyHubSink{Hub: readyHub}
	}

	outboxReg := cfg.OutboxRegistry
	if outboxReg == nil {
		outboxReg = outbox.NewDestRegistry()
	}

	initRole := cfg.InitialRole
	if initRole == 0 {
		if cfg.StartFenced {
			initRole = queueengine.RoleFollower
		} else {
			initRole = queueengine.RolePrimary
		}
	}

	primaryCh := make(chan struct{})
	if initRole != queueengine.RolePrimary || cfg.StartFenced {
		close(primaryCh)
	}

	scrubInterval := cfg.ColdLogScrubInterval
	if scrubInterval == 0 {
		scrubInterval = defaultQueueColdScrubInterval
	}
	scrubBudget := cfg.ColdLogScrubBudgetBytes
	if scrubBudget <= 0 {
		scrubBudget = coldlog.DefaultScrubBudgetBytes
	}

	g := &QueueGroup{
		cfg:                cfg,
		groupID:            cfg.GroupID,
		nodeID:             cfg.NodeID,
		clock:              clk,
		logger:             cfg.Logger,
		walCoord:           cfg.WALCoord,
		wal:                w,
		pebbleDB:           cfg.PebbleDB,
		memDB:              cfg.MemDB,
		markerMgr:          markerMgr,
		metaFS:             normalizeFileStore(cfg.MetaFS),
		deferEngineApply:   cfg.DeferEngineApply,
		arenaBudget:        cfg.ArenaBudget,
		readPool:           cfg.ReadBufferPool,
		readyHub:           readyHub,
		ownsReadyHub:       ownsReadyHub,
		readySink:          readySink,
		outboxReg:          outboxReg,
		overlayBytes:       overlayLimit,
		primaryCh:          primaryCh,
		ptrToPart:          make(map[stqueue.PointerKey]partition.PartitionID),
		nonceFlight:        make(map[queueengine.ClaimWorkNonceKey]chan struct{}),
		partitions:         make(map[partition.PartitionID]*queueGroupPartition),
		reclaimedBelow:     make(map[partition.PartitionID]partition.OwnershipEpoch),
		cpActivatedEpochs:  make(map[partition.PartitionID]partition.OwnershipEpoch),
		cpKnownEpochs:      make(map[partition.PartitionID]partition.OwnershipEpoch),
		partOpLocks:        make(map[partition.PartitionID]*sync.Mutex),
		knownColdLogParts:  make(map[partition.PartitionID]struct{}),
		pendingApplyByPart: make(map[partition.PartitionID]int),
		snapIDSalt:         nextKVGroupSnapIDSalt(),
		scrubInterval:      scrubInterval,
		scrubBudgetBytes:   scrubBudget,
	}
	g.lastScrubMono.Store(int64(clk.MonoNow()))
	g.role.Store(uint32(initRole))
	if cfg.DeferEngineApply {
		g.maxOverlayBytes.Store(overlayLimit)
	} else {
		g.maxOverlayBytes.Store(-1)
	}

	// Register built-in OpKindEnqueue handler if not already registered.
	if _, exists := g.outboxReg.Lookup(outbox.OpKindEnqueue); !exists {
		if err := g.outboxReg.Register(outbox.OpKindEnqueue, g.handleOutboxEnqueue); err != nil {
			if markerMgr != nil {
				_ = markerMgr.Close()
			}
			return nil, fmt.Errorf("cluster: register OpKindEnqueue handler: %w", err)
		}
	}

	g.staging = &queueGroupStaging{group: g}
	g.engAdapter = &queueGroupEngine{group: g}

	var pressureFn func()
	var pressureThreshold int64
	if cfg.DeferEngineApply && cfg.OnOverlayPressure != nil {
		pressureFn = cfg.OnOverlayPressure
		pressureThreshold = pressureBytes
	}

	localCommit := shard.LocalCommitPersist
	applyMode := shard.ApplyModeManual
	visMode := shard.VisibilityApplied
	if cfg.DeferEngineApply {
		visMode = shard.VisibilityCommitOverlay
		localCommit = shard.LocalCommitDeferred
		if w != nil {
			applyMode = shard.ApplyModeExternalPersist
		} else {
			applyMode = shard.ApplyModeBackground
		}
	}

	rt, err := shard.OpenRuntime(context.Background(), shard.RuntimeConfig{
		ShardID:                   cfg.GroupID,
		RecordType:                wal.RecPartitionBatch,
		VisibilityMode:            visMode,
		ApplyNeedsPersistedCommit: true,
		ApplyMode:                 applyMode,
		Engine:                    g.engAdapter,
		WAL:                       w,
		WALCoord:                  cfg.WALCoord,
		Clock:                     clk,
		Logger:                    cfg.Logger,
		DirtySet:                  cfg.DirtySet,
		StartFenced:               cfg.StartFenced,
		AllowZeroInitialTerm:      true,
		CommitTracking:            cfg.CommitTracking,
		LocalCommitPolicy:         localCommit,
		OnStagingPressure:         pressureFn,
		StagingPressureBytes:      pressureThreshold,
		ReplayDrainBytes:          max(overlayLimit/2, 1),
		NodeID:                    cfg.NodeID,
		OnRuntimeCreated: func(r *shard.Runtime) {
			r.SetBackgroundApplyProbes(
				func() {
					if hookPtr := g.beforeApplyHook.Load(); hookPtr != nil && *hookPtr != nil {
						(*hookPtr)()
					}
				},
				func() {
					if hookPtr := g.afterApplyHook.Load(); hookPtr != nil && *hookPtr != nil {
						(*hookPtr)()
					}
				},
			)
		},
	})
	if err != nil {
		_ = g.engAdapter.Close()
		return nil, err
	}
	g.rt = rt
	if w == nil {
		rt.SetTerm(0)
	} else if st, ok := w.ShardState(cfg.GroupID); !ok || st.LastTerm == 0 {
		rt.SetTerm(0)
	}
	if g.readyHub != nil {
		g.readyHub.SetPriorityResolvers(g.resolvePriorityLockFree, g.resolveScopePriorityLockFree)
	}
	return g, nil
}

func (g *QueueGroup) refreshPriorityParts() {
	if g == nil {
		return
	}
	g.mu.RLock()
	g.refreshPriorityPartsLocked()
	g.mu.RUnlock()
}

func (g *QueueGroup) refreshPriorityPartsLocked() {
	if len(g.partitions) == 0 {
		g.priorityParts.Store(nil)
		return
	}
	ids := make([]partition.PartitionID, 0, len(g.partitions))
	for pid, p := range g.partitions {
		if p != nil && p.qv2 != nil && p.isActiveForReady() {
			ids = append(ids, pid)
		}
	}
	if len(ids) == 0 {
		g.priorityParts.Store(nil)
		return
	}
	slices.Sort(ids)
	parts := make([]*queueengine.Partition, 0, len(ids))
	for _, pid := range ids {
		if p := g.partitions[pid]; p != nil && p.qv2 != nil {
			parts = append(parts, p.qv2)
		}
	}
	g.priorityParts.Store(&parts)
}

func (g *QueueGroup) resolvePriorityLockFree(ptr stqueue.PointerKey) uint16 {
	partsPtr := g.priorityParts.Load()
	if partsPtr != nil {
		for _, p := range *partsPtr {
			if prio, ok := p.ResolveExplicitPriority(ptr); ok {
				return prio
			}
		}
	}
	return stqueue.DefaultScopePriority
}

func (g *QueueGroup) resolveScopePriorityLockFree(level uint8, scope stqueue.ScopePath) uint16 {
	var zeroScope [16]byte
	defaultPrio := stqueue.DefaultScopePriority
	if level == stqueue.ScopeLevelL1 && scope.L1 != zeroScope {
		defaultPrio = stqueue.PriorityAccountFree
	}
	partsPtr := g.priorityParts.Load()
	if partsPtr != nil {
		for _, p := range *partsPtr {
			if prio, ok := p.ResolveExplicitScopePriority(level, scope); ok {
				return prio
			}
		}
	}
	return defaultPrio
}

func (g *QueueGroup) log() *slog.Logger { return defaultLogger(g.logger) }

// Runtime returns the underlying shard.Runtime.
func (g *QueueGroup) Runtime() *shard.Runtime { return g.rt }

// Watermarks reports the group's replication and WAL watermarks.
func (g *QueueGroup) Watermarks() shard.Watermarks { return g.rt.Watermarks() }

// ShardID returns the physical replication group ID.
func (g *QueueGroup) ShardID() uint32 { return g.groupID }

// GroupID returns the physical replication group ID.
func (g *QueueGroup) GroupID() uint32 { return g.groupID }

// EngineAppliedLSN returns the highest GroupLSN applied to pebblepool/queueengine.
func (g *QueueGroup) EngineAppliedLSN() uint64 { return g.appliedGroupLSN.Load() }

// HasInstallMarker reports whether an incomplete install marker is present.
func (g *QueueGroup) HasInstallMarker() (bool, error) { return g.hasInstallMarker() }

// PebbleDB returns the shared pebblepool.DB backing this QueueGroup, or nil.
func (g *QueueGroup) PebbleDB() *pebblepool.DB {
	if g == nil {
		return nil
	}
	return g.pebbleDB
}

// IsMemBacked reports whether this QueueGroup is backed by an in-memory MemDB.
func (g *QueueGroup) IsMemBacked() bool { return g != nil && g.memDB != nil }

// ReadyHub returns the configured ReadyHub, if any.
func (g *QueueGroup) ReadyHub() *queueengine.ReadyHub { return g.readyHub }

// ArenaBudget returns the shared ElasticArenaBudget, if any.
func (g *QueueGroup) ArenaBudget() *queueengine.ElasticArenaBudget { return g.arenaBudget }

// ReadBufferPool returns the shared coldlog.ReadBufferPool, if any.
func (g *QueueGroup) ReadBufferPool() *coldlog.ReadBufferPool { return g.readPool }

// Role returns the group's current queueengine.Role (RolePrimary or RoleFollower).
func (g *QueueGroup) Role() queueengine.Role {
	return queueengine.Role(g.role.Load())
}

// clearReadyHubLocked clears ptrToPart and evicts or wipes this group's
// entries from ReadyHub. Caller MUST hold g.readyPublishMu.
func (g *QueueGroup) clearReadyHubLocked() {
	var snapPtrs []stqueue.PointerKey
	g.ptrPartMu.Lock()
	if len(g.ptrToPart) > 0 {
		if g.readyHub != nil && !g.ownsReadyHub {
			snapPtrs = make([]stqueue.PointerKey, 0, len(g.ptrToPart))
			for ptr := range g.ptrToPart {
				snapPtrs = append(snapPtrs, ptr)
			}
		}
		g.ptrToPart = make(map[stqueue.PointerKey]partition.PartitionID)
	}
	g.ptrPartMu.Unlock()

	if g.readyHub != nil {
		if g.ownsReadyHub {
			g.readyHub.SyncReady(nil)
		} else {
			// Always invoke EvictPointers on shared hubs (even when snapPtrs is
			// empty) so syncGen advances and fences any in-flight off-lock probe.
			g.readyHub.EvictPointers(snapPtrs)
		}
	}
}

// SetRole updates the group role and propagates it to all mounted partitions.
// Must not be called while holding RuntimeStage or QueueGroupControlApply.
func (g *QueueGroup) SetRole(role queueengine.Role) {
	if role != queueengine.RolePrimary && role != queueengine.RoleFollower {
		return
	}
	g.roleMu.Lock()
	prevRole := queueengine.Role(g.role.Load())
	if role == queueengine.RolePrimary && g.rt != nil && (g.rt.Closed() || g.rt.Fenced() || g.rt.ReplicaOnly()) {
		role = queueengine.RoleFollower
	}
	g.role.Store(uint32(role))
	if role == queueengine.RolePrimary {
		g.reopenPrimaryAbortCh()
	} else {
		g.closePrimaryAbortCh()
	}
	parts := g.sortedPartitionsSnapshot()
	for _, p := range parts {
		if p.qv2 != nil {
			p.qv2.SetRole(role)
		}
	}
	if role == queueengine.RoleFollower {
		// Clear ReadyHub + ptrToPart while still holding roleMu so a rapid
		// RoleFollower -> RolePrimary bounce cannot skip eviction on owned or
		// shared hubs.
		func() {
			g.readyPublishMu.Lock()
			defer g.readyPublishMu.Unlock()
			g.clearReadyHubLocked()
		}()
	}
	g.roleMu.Unlock()

	if role == queueengine.RoleFollower {
		for _, p := range parts {
			p.clearClaimReplay()
			p.signalWake()
		}
		if g.readyHub != nil {
			g.readyHub.WakeAll()
		}
	}
	if prevRole != role && g.cfg.OnLifecycleChange != nil {
		g.cfg.OnLifecycleChange()
	}
}

// OnBecamePrimary switches all mounted partitions to RolePrimary when unfenced
// and populates ReadyHub from active partitions.
func (g *QueueGroup) OnBecamePrimary() {
	g.SetRole(queueengine.RolePrimary)
	if g.Role() == queueengine.RolePrimary {
		_ = g.SyncReadyHub(context.Background())
	}
}

// OnSteppedDown switches all mounted partitions to RoleFollower and closes any
// active move-snapshot read sessions to release movePins promptly.
func (g *QueueGroup) OnSteppedDown() {
	g.SetRole(queueengine.RoleFollower)
	g.closeAllPartSnapReads()
}

// FollowerColdPayloadReads returns the cumulative cold payload reads performed
// while acting as a follower across all mounted partitions (must always be 0).
func (g *QueueGroup) FollowerColdPayloadReads() uint64 {
	var total uint64
	for _, p := range g.sortedPartitionsSnapshot() {
		if p.qv2 != nil {
			total += p.qv2.FollowerColdPayloadReads()
		}
	}
	return total
}

// FollowerExactIndexProbes returns the cumulative exact-index probes performed
// while acting as a follower across all mounted partitions (must always be 0).
func (g *QueueGroup) FollowerExactIndexProbes() uint64 {
	var total uint64
	for _, p := range g.sortedPartitionsSnapshot() {
		if p.qv2 != nil {
			total += p.qv2.FollowerExactIndexProbes()
		}
	}
	return total
}

// Partition returns the mounted *queueengine.Partition for partID, or nil if absent.
func (g *QueueGroup) Partition(partID partition.PartitionID) *queueengine.Partition {
	if p := g.partition(partID); p != nil {
		return p.qv2
	}
	return nil
}

// AllPartitions returns all non-reclaimed *queueengine.Partition instances sorted by PartitionID.
func (g *QueueGroup) AllPartitions() []*queueengine.Partition {
	parts := g.sortedPartitionsSnapshot()
	out := make([]*queueengine.Partition, 0, len(parts))
	for _, p := range parts {
		p.mu.RLock()
		rec := p.reclaimed
		p.mu.RUnlock()
		if !rec && p.qv2 != nil {
			out = append(out, p.qv2)
		}
	}
	return out
}

// OverlayBytes returns the total staged-but-unapplied bytes queued in this group.
func (g *QueueGroup) OverlayBytes() int64 {
	if g == nil {
		return 0
	}
	g.applyQMu.Lock()
	b := g.applyQueueBytes
	g.applyQMu.Unlock()
	return b
}

// OverlayBudget returns the current overlay byte budget for this group.
func (g *QueueGroup) OverlayBudget() int64 {
	if g == nil {
		return 0
	}
	if override := g.overlayBytesOverride.Load(); override > 0 {
		return override
	}
	return g.overlayBytes
}

// SetMaxOverlayBytes dynamically adjusts this group's WAL staging/overlay byte
// ceiling when the node rebalances staging budgets across mounted shards.
func (g *QueueGroup) SetMaxOverlayBytes(limit int64) {
	if g == nil || limit <= 0 {
		return
	}
	g.overlayBytesOverride.Store(limit)
	if g.deferEngineApply {
		g.maxOverlayBytes.Store(limit)
	}
}

// PersistedCommitLSN returns the highest GroupLSN durably persisted to the WAL
// commit metadata for this group.
func (g *QueueGroup) PersistedCommitLSN() uint64 {
	if g == nil {
		return 0
	}
	return g.persistedCommitLSN.Load()
}

// LastCheckpointLSN returns the highest GroupLSN durably covered by checkpoints
// across all mounted partitions in this group.
func (g *QueueGroup) LastCheckpointLSN() uint64 {
	if g == nil {
		return 0
	}
	applied := g.AppliedLSN()
	if floor := g.WALReclaimFloor(); floor > 0 && floor-1 < applied {
		return floor - 1
	}
	return applied
}

// PartitionEpoch returns the local OwnershipEpoch for partID if hosted.
func (g *QueueGroup) PartitionEpoch(partID partition.PartitionID) (partition.OwnershipEpoch, bool) {
	if g == nil || !partID.Valid() {
		return 0, false
	}
	p := g.partition(partID)
	if p == nil {
		return 0, false
	}
	p.mu.RLock()
	ep := p.localEpoch
	rec := p.reclaimed
	p.mu.RUnlock()
	if rec || !ep.Valid() {
		return 0, false
	}
	return ep, true
}

// HasLeaderWork reports whether this group has active primary state that
// benefits from periodic leader passes (scavenging expired leases, syncing
// due cold pointers into ReadyHub, or pruning expired ClaimWork replay entries).
func (g *QueueGroup) HasLeaderWork() bool {
	if g == nil || g.rt == nil || g.rt.Closed() || g.rt.UnhealthyError() != nil {
		return false
	}
	if g.HasPendingApply() {
		return true
	}
	g.mu.RLock()
	for _, p := range g.partitions {
		if p.retired.Load() || p.qv2 == nil {
			continue
		}
		if _, active := p.activePrimaryEpoch(); !active {
			continue
		}
		if p.qv2.HasLeaderWork() || p.hasClaimReplayEntries() {
			g.mu.RUnlock()
			return true
		}
	}
	g.mu.RUnlock()
	return false
}

func (g *QueueGroup) markDirty() {
	if g != nil && g.cfg.DirtySet != nil {
		g.cfg.DirtySet.MarkDirty(g.groupID)
	}
}

// HasPendingReplicaDigest reports whether any active primary partition in this
// group still needs a baseline or verification OpReplicaDigest emission.
// Uses strictly lock-free atomics on each Partition so it never acquires
// QueueCommit under QueueGroupMu.
func (g *QueueGroup) HasPendingReplicaDigest() bool {
	if g == nil || g.rt == nil || g.rt.Closed() || g.rt.UnhealthyError() != nil {
		return false
	}
	g.mu.RLock()
	for _, p := range g.partitions {
		if p.retired.Load() || p.qv2 == nil {
			continue
		}
		if _, active := p.activePrimaryEpoch(); !active {
			continue
		}
		lastNon := partition.PartitionSeq(p.qv2.LastNonDigestSeq())
		if lastNon == 0 {
			continue
		}
		digestSeq := p.qv2.DigestSeq()
		baselineSeq := max(partition.PartitionSeq(p.lastEmittedDigestAppliedSeq.Load()), partition.PartitionSeq(digestSeq))
		if digestSeq == 0 || lastNon > baselineSeq || p.qv2.HasUnverifiedDigestWork() {
			g.mu.RUnlock()
			return true
		}
	}
	g.mu.RUnlock()
	return false
}

// HasMaintenanceWork reports whether this group has unsealed coldlog segments,
// pending SST flushes, reclaimable/relocatable sealed coldlog garbage, or
// expired migration sessions awaiting the 1s queue maintenance pass.
// Checkpoint and WAL reclaim readiness are tracked separately via reclaimDirty.
func (g *QueueGroup) HasMaintenanceWork() bool {
	if g == nil || g.rt == nil || g.rt.Closed() || g.rt.NeedsCatchup() || g.rt.Installing() || g.rt.Wiping() {
		return false
	}
	uerr := g.rt.UnhealthyError()
	if uerr != nil && !isRecoverableSpacePressureErr(uerr) {
		return false
	}
	if g.hasExpiredMigrationSessions() {
		return true
	}
	thresh := g.pendingCutThreshold()
	spacePressure := isRecoverableSpacePressureErr(uerr)
	for _, p := range g.sortedPartitionsSnapshot() {
		if p.retired.Load() || p.coldLog == nil {
			continue
		}
		p.mu.RLock()
		skip := p.reclaimed || p.reclaimFencing || p.frozen || p.freezeFencing
		p.mu.RUnlock()
		if skip {
			continue
		}
		if p.coldStore != nil && (p.coldStore.NeedsSSTFlush() || p.coldStore.Stats().PendingDeltaEntries > 0 || p.coldStore.HasUnsweptWindowedBulkCancels()) {
			return true
		}
		if g.partNeedsPreGCCheckpoint(p, thresh, spacePressure, false) {
			return true
		}
		for _, seg := range p.coldLog.ListSegments() {
			if !seg.Sealed {
				if seg.RecordCount > 0 {
					return true
				}
				continue
			}
			// Sealed segments with active pins cannot be recycled or relocated
			// until their pins drop; avoid spinning while pinned.
			if seg.ReadPins > 0 || seg.SnapPins > 0 || seg.MovePins > 0 || seg.RelocPins > 0 {
				continue
			}
			if seg.EligibleGC {
				return true
			}
			if p.coldGCDirty.Load() {
				return true
			}
			if p.coldStore == nil {
				continue
			}
			m, ok := p.coldStore.SegmentManifest(seg.SegmentID)
			if !ok {
				continue
			}
			if m.LiveCount == 0 {
				return true
			}
			if m.DeadCount > 0 && seg.FileSize > 0 && float64(m.LiveBytes)/float64(seg.FileSize) < coldstore.DefaultGCRelocateLiveRatio {
				return true
			}
		}
	}
	return false
}

// SealIdleOlderThan seals any active non-empty coldlog segments across mounted
// partitions that have been idle for at least maxAge.
func (g *QueueGroup) SealIdleOlderThan(maxAge time.Duration) (int, error) {
	if g == nil || g.rt == nil || g.rt.Closed() {
		return 0, engine.ErrEngineClosed
	}
	if maxAge < 0 {
		return 0, nil
	}
	var (
		totalSealed int
		firstErr    error
	)
	err := g.rt.WithEngine(func(shard.Engine) error {
		for _, p := range g.sortedPartitionsSnapshot() {
			if p.retired.Load() || p.coldLog == nil {
				continue
			}
			p.mu.RLock()
			skip := p.reclaimed || p.frozen || p.freezeFencing
			p.mu.RUnlock()
			if skip {
				continue
			}
			sealed, serr := p.coldLog.SealIdleOlderThan(maxAge)
			totalSealed += sealed
			if sealed > 0 {
				p.coldGCDirty.Store(true)
			}
			if serr != nil && !errors.Is(serr, coldlog.ErrClosed) {
				g.observeColdErr(serr)
				if firstErr == nil {
					firstErr = serr
				}
			}
		}
		return nil
	})
	if err != nil {
		return totalSealed, mapQueueGroupErr(err)
	}
	return totalSealed, firstErr
}

// DefaultQueuePartitionIDBase places fallback single-partition Queue IDs
// (when a Table has no QueuePartitionCount) in a disjoint namespace from KV
// partition IDs (1..N) while remaining within uint32 bounds.
const DefaultQueuePartitionIDBase uint64 = 1 << 31

func defaultQueuePartitionIDForGroup(groupID uint32) partition.PartitionID {
	if groupID == 0 {
		return partition.PartitionID(DefaultQueuePartitionIDBase | 1)
	}
	return partition.PartitionID(DefaultQueuePartitionIDBase | uint64(groupID&0x7fffffff))
}

// QueueGroupMetrics summarizes Queue v2 storage, GC, read, and apply health
// counters across all mounted partitions in one QueueGroup.
type QueueGroupMetrics struct {
	ColdLogDiskBytes         uint64
	ColdLogLiveBytes         uint64
	ColdLogGarbageBytes      uint64
	ColdLogActiveSegments    int64
	ColdLogSealedSegments    int64
	ColdLogRecycledTotal     uint64
	ColdLogRelocatedTotal    uint64
	ColdLogHalted            bool
	ColdLogHaltErr           string
	ColdReadsTotal           uint64
	ColdReadBytesTotal       uint64
	SSTIngestsTotal          uint64
	SSTWriteStallsTotal      uint64
	PendingDeltaEntries      int64
	FollowerColdPayloadReads uint64
	FollowerExactIndexProbes uint64
	ApplyErrorsTotal         uint64

	ColdClaimReadsTotal            uint64
	ColdClaimReadBytesTotal        uint64
	ColdRelocationReadsTotal       uint64
	ColdRelocationReadBytesTotal   uint64
	ColdTransferReadsTotal         uint64
	ColdTransferReadBytesTotal     uint64
	ArenaLiveBytes                 int64
	ColdSegmentMissingTotal        uint64
	ReplicaDigestChecksTotal       uint64
	ReplicaDigestMismatchesTotal   uint64
	ReadyHubOverflowed             bool
	ReadyHubRotateProbesTotal      uint64
	ParkedPointers                 int64
	ParkOldestOverdueMS            int64
	ParkExpiredTotal               uint64
	ParkExpirySupersededTotal      uint64
	ParkExpiryBudgetExhaustedTotal uint64
	ParkExpiryLagSumMS             uint64
	ParkExpiryLagCount             uint64
	ParkExpiryLagMaxMS             int64
	OldestExpiredProvisionalAgeMS  int64
	OldestExpiredConfirmedAgeMS    int64
}

// QueueGroupPartitionCounters holds monotonic per-partition counters so
// metrics scrapers can compute deltas per PartitionID without spiking when a
// partition moves out of a QueueGroup.
type QueueGroupPartitionCounters struct {
	ColdLogRecycledTotal            uint64
	ColdLogRelocatedTotal           uint64
	SSTIngestsTotal                 uint64
	SSTWriteStallsTotal             uint64
	FollowerColdPayloadReads        uint64
	FollowerExactIndexProbes        uint64
	ColdSegmentMissingTotal         uint64
	ColdCountMismatchesTotal        uint64
	ReplicaDigestChecksTotal        uint64
	ReplicaDigestMismatchesTotal    uint64
	ParkExpiredTotal                uint64
	ParkExpirySupersededTotal       uint64
	ProvisionalBudgetExhaustedTotal uint64
	ConfirmedBudgetExhaustedTotal   uint64
}

// SetRotateProbeTrigger installs an async callback invoked when ReadyHub is
// saturated and a claim triggers a rotating overflow probe.
func (g *QueueGroup) SetRotateProbeTrigger(fn func(nowMS, lookaheadMS int64)) {
	if g == nil {
		return
	}
	if fn == nil {
		g.rotateProbeTrigger.Store(nil)
		return
	}
	g.rotateProbeTrigger.Store(&fn)
}

func (g *QueueGroup) triggerRotateProbe(nowMS, lookaheadMS int64) bool {
	if g == nil {
		return false
	}
	p := g.rotateProbeTrigger.Load()
	if p == nil || *p == nil {
		return false
	}
	(*p)(nowMS, lookaheadMS)
	return true
}

// observeColdErr latches coldlog.ErrColdHalted onto this QueueGroup and marks
// the shard.Runtime unhealthy so the controller can fail over the replica.
// Recoverable disk-space pressure errors (coldlog.ErrNoSpace, ENOSPC, EDQUOT)
// never latch coldHalted or fatal unhealthy state so GC can keep recycling.
func (g *QueueGroup) observeColdErr(err error) error {
	if err == nil || g == nil {
		return err
	}
	if isRecoverableSpacePressureErr(err) || errors.Is(err, queueengine.ErrColdSegmentMissing) {
		return err
	}
	if errors.Is(err, coldlog.ErrColdHalted) {
		g.coldHalted.Store(true)
		msg := err.Error()
		g.coldHaltErr.Store(&msg)
	}
	if g.rt != nil {
		g.rt.RecordReadError(err)
	}
	return err
}

// ColdHalted reports whether any coldlog store in this QueueGroup has latched
// ErrColdHalted.
func (g *QueueGroup) ColdHalted() bool {
	if g == nil {
		return false
	}
	if g.coldHalted.Load() {
		return true
	}
	for _, p := range g.sortedPartitionsSnapshot() {
		if p.coldLog != nil && p.coldLog.HaltedErr() != nil {
			return true
		}
	}
	return false
}

// ColdHaltErr returns the latched coldlog halt error string, if any.
func (g *QueueGroup) ColdHaltErr() string {
	if g == nil {
		return ""
	}
	if msg := g.coldHaltErr.Load(); msg != nil && *msg != "" {
		return *msg
	}
	for _, p := range g.sortedPartitionsSnapshot() {
		if p.coldLog != nil {
			if herr := p.coldLog.HaltedErr(); herr != nil {
				return herr.Error()
			}
		}
	}
	return ""
}

// ApplyErrors returns the cumulative fatal apply error count on this QueueGroup.
func (g *QueueGroup) ApplyErrors() uint64 {
	if g == nil {
		return 0
	}
	return g.applyErrors.Load()
}

// SyncReadyHubCalls returns the number of full SyncReadyHub scans executed on
// this QueueGroup.
func (g *QueueGroup) SyncReadyHubCalls() uint64 {
	if g == nil {
		return 0
	}
	return g.syncReadyHubCalls.Load()
}

// MetricsSnapshot aggregates Queue v2 storage, GC, cold-read, SST, follower
// invariant, and apply-error counters across all live partitions in this group.
func (g *QueueGroup) MetricsSnapshot() QueueGroupMetrics {
	if g == nil {
		return QueueGroupMetrics{}
	}
	out := QueueGroupMetrics{
		ColdLogHalted:      g.coldHalted.Load(),
		ColdReadsTotal:     g.coldReadsTotal.Load(),
		ColdReadBytesTotal: g.coldReadBytesTotal.Load(),
		ApplyErrorsTotal:   g.applyErrors.Load(),

		ColdClaimReadsTotal:            g.claimReads.Calls.Load(),
		ColdClaimReadBytesTotal:        g.claimReads.Bytes.Load(),
		ColdRelocationReadsTotal:       g.relocationReads.Calls.Load(),
		ColdRelocationReadBytesTotal:   g.relocationReads.Bytes.Load(),
		ColdTransferReadsTotal:         g.transferReads.Calls.Load(),
		ColdTransferReadBytesTotal:     g.transferReads.Bytes.Load(),
		ReadyHubRotateProbesTotal:      g.rotateProbesTotal.Load(),
		ParkExpiryBudgetExhaustedTotal: g.parkExpiryBudgetExhaustedTotal.Load(),
	}
	isPrimary := g.Role() == queueengine.RolePrimary
	var nowMS int64
	if isPrimary && g.clock != nil {
		nowMS = g.clock.NowMS()
	}
	if g.readyHub != nil {
		out.ReadyHubOverflowed = g.readyHub.IsOverflowed()
	}
	if msg := g.coldHaltErr.Load(); msg != nil {
		out.ColdLogHaltErr = *msg
	}
	for _, p := range g.sortedPartitionsSnapshot() {
		if p.retired.Load() {
			continue
		}
		if p.coldLog != nil {
			if herr := p.coldLog.HaltedErr(); herr != nil {
				out.ColdLogHalted = true
				if out.ColdLogHaltErr == "" {
					out.ColdLogHaltErr = herr.Error()
				}
			}
		}
		if p.coldStore != nil {
			ds := p.coldStore.DiskStats()
			out.ColdLogDiskBytes += ds.TotalSegmentBytes
			out.ColdLogLiveBytes += ds.LiveBytes
			out.ColdLogGarbageBytes += ds.GarbageBytes
			out.ColdLogActiveSegments += int64(ds.ActiveSegments)
			out.ColdLogSealedSegments += int64(ds.SealedSegments)
			out.ColdLogRecycledTotal += ds.RecycledTotal
			out.ColdLogRelocatedTotal += ds.RelocatedTotal

			cs := p.coldStore.Stats()
			out.SSTIngestsTotal += cs.SSTIngests
			out.SSTWriteStallsTotal += cs.WriteStalls
			out.PendingDeltaEntries += int64(cs.PendingDeltaEntries)
		}
		if p.qv2 != nil {
			out.FollowerColdPayloadReads += p.qv2.FollowerColdPayloadReads()
			out.FollowerExactIndexProbes += p.qv2.FollowerExactIndexProbes()
			out.ColdSegmentMissingTotal += p.qv2.ColdSegmentMissingCount()
			out.ReplicaDigestChecksTotal += p.qv2.DigestChecks()
			out.ReplicaDigestMismatchesTotal += p.qv2.DigestMismatches()
			pm := p.qv2.ParkExpiryMetrics(nowMS)
			out.ParkExpiredTotal += pm.ParkExpiredTotal
			out.ParkExpirySupersededTotal += pm.ParkExpirySuperseded
			out.ParkExpiryLagSumMS += pm.ParkExpiryLagSumMS
			out.ParkExpiryLagCount += pm.ParkExpiryLagCount
			if pm.ParkExpiryLagMaxMS > out.ParkExpiryLagMaxMS {
				out.ParkExpiryLagMaxMS = pm.ParkExpiryLagMaxMS
			}
			if isPrimary {
				if _, active := p.activePrimaryEpoch(); active {
					out.ParkedPointers += pm.ParkedPointers
					prov, confirmed := p.qv2.OldestExpiredLeaseAgesMS(nowMS)
					out.OldestExpiredProvisionalAgeMS = max(out.OldestExpiredProvisionalAgeMS, prov)
					out.OldestExpiredConfirmedAgeMS = max(out.OldestExpiredConfirmedAgeMS, confirmed)
					if pm.OldestOverdueMS > out.ParkOldestOverdueMS {
						out.ParkOldestOverdueMS = pm.OldestOverdueMS
					}
				}
			}
			if ar := p.qv2.Arena(); ar != nil {
				out.ArenaLiveBytes += ar.Stats().LiveBytes
			}
		}
	}
	return out
}

// PartitionCountersSnapshot returns monotonic per-partition counters keyed by
// PartitionID across all live (non-retired) partitions in this QueueGroup.
func (g *QueueGroup) PartitionCountersSnapshot() map[partition.PartitionID]QueueGroupPartitionCounters {
	if g == nil {
		return nil
	}
	parts := g.sortedPartitionsSnapshot()
	out := make(map[partition.PartitionID]QueueGroupPartitionCounters, len(parts))
	for _, p := range parts {
		if p.retired.Load() {
			continue
		}
		var c QueueGroupPartitionCounters
		if p.coldStore != nil {
			ds := p.coldStore.DiskStats()
			c.ColdLogRecycledTotal = ds.RecycledTotal
			c.ColdLogRelocatedTotal = ds.RelocatedTotal
			cs := p.coldStore.Stats()
			c.SSTIngestsTotal = cs.SSTIngests
			c.SSTWriteStallsTotal = cs.WriteStalls
			c.ColdCountMismatchesTotal = cs.GCCountMismatches
		}
		if p.qv2 != nil {
			c.FollowerColdPayloadReads = p.qv2.FollowerColdPayloadReads()
			c.FollowerExactIndexProbes = p.qv2.FollowerExactIndexProbes()
			c.ColdSegmentMissingTotal = p.qv2.ColdSegmentMissingCount()
			c.ReplicaDigestChecksTotal = p.qv2.DigestChecks()
			c.ReplicaDigestMismatchesTotal = p.qv2.DigestMismatches()
			pm := p.qv2.ParkExpiryMetrics(0)
			c.ParkExpiredTotal = pm.ParkExpiredTotal
			c.ParkExpirySupersededTotal = pm.ParkExpirySuperseded
			c.ProvisionalBudgetExhaustedTotal, c.ConfirmedBudgetExhaustedTotal = p.qv2.ScavengeBudgetExhaustions()
		}
		out[p.partID] = c
	}
	return out
}

const defaultPendingCutCheckpointThreshold = 64_000

func (g *QueueGroup) pendingCutThreshold() int {
	if g != nil && g.pendingCutCheckpointThreshold > 0 {
		return g.pendingCutCheckpointThreshold
	}
	return defaultPendingCutCheckpointThreshold
}

func (p *queueGroupPartition) notePendingColdCancelSeq(seq uint64) {
	for {
		cur := p.pendingColdCancelSeq.Load()
		if seq <= cur {
			return
		}
		if p.pendingColdCancelSeq.CompareAndSwap(cur, seq) {
			return
		}
	}
}

func isColdCancelRuleEnvelope(env partition.MutationEnvelope) bool {
	if env.BatchCount != 1 || len(env.Payload) < 6 {
		return false
	}
	op := queueengine.OpKind(env.Payload[5])
	return op == queueengine.OpCancelGroup || op == queueengine.OpBulkCancel || op == queueengine.OpCancelPointer
}

const defaultPreGCCancelCheckpointCooldown = 30 * time.Second

func (g *QueueGroup) partNeedsPreGCCheckpoint(p *queueGroupPartition, thresh int, spacePressure, enforceCooldown bool) bool {
	if p == nil || p.qv2 == nil {
		return false
	}
	pendingCut := p.qv2.PendingCutSize()
	if pendingCut == 0 {
		return false
	}
	if pendingCut >= thresh || spacePressure {
		return true
	}
	if p.coldStore == nil || p.coldStore.DiskStats().SealedSegments == 0 {
		return false
	}
	if cancelSeq := p.pendingColdCancelSeq.Load(); cancelSeq > 0 && cancelSeq > uint64(p.qv2.CheckpointSeq()) {
		if !enforceCooldown || !p.hasPreGCCancelCkpt.Load() || g.clock == nil ||
			int64(g.clock.MonoNow())-p.lastPreGCCancelCkptMono.Load() >= int64(defaultPreGCCancelCheckpointCooldown) {
			return true
		}
	}
	return p.qv2.Stats().ColdItems == 0
}

func (g *QueueGroup) preGCCheckpointCandidates() []*queueGroupPartition {
	if g == nil || g.rt == nil || g.rt.Closed() || g.rt.NeedsCatchup() || g.rt.Installing() || g.rt.Wiping() {
		return nil
	}
	thresh := g.pendingCutThreshold()
	spacePressure := isRecoverableSpacePressureErr(g.UnhealthyError())
	var candidates []*queueGroupPartition
	for _, p := range g.sortedPartitionsSnapshot() {
		if p.retired.Load() || p.qv2 == nil {
			continue
		}
		p.mu.RLock()
		skip := p.reclaimed || p.reclaimFencing || p.frozen || p.freezeFencing
		p.mu.RUnlock()
		if skip {
			continue
		}
		if g.partNeedsPreGCCheckpoint(p, thresh, spacePressure, true) {
			candidates = append(candidates, p)
		}
	}
	return candidates
}

// preGCCheckpointPartitions checkpoints only the qualifying partitions before
// coldlog GC without forcing a group-wide checkpoint across active siblings and
// without advancing group WAL floors or qgroup_ckpt.bin sidecars ahead of
// uncheckpointed partitions.
func (g *QueueGroup) preGCCheckpointPartitions(ctx context.Context, candidates []*queueGroupPartition) error {
	if len(candidates) == 0 {
		return nil
	}
	if ctx == nil {
		ctx = context.Background()
	}
	if err := ctx.Err(); err != nil {
		return contextCauseOrErr(ctx)
	}
	if g.rt.Closed() {
		return engine.ErrEngineClosed
	}
	var firstErr error
	err := g.rt.WithEnginePinned(true, func(shard.Engine) error {
		// Serialize queue_v2_checkpoint.bin and Single-Cut Pebble commits
		// against staged partition directory swaps and deferred reclaimed
		// directory removals (snapImportMu.Lock). Strictly below
		// RuntimeReclaim and strictly above QueueGroupPartGC/QueueColdGate/PebblePool.
		g.snapImportMu.RLock()
		defer g.snapImportMu.RUnlock()

		for _, p := range candidates {
			if ctx.Err() != nil {
				return contextCauseOrErr(ctx)
			}
			if p.retired.Load() || p.qv2 == nil {
				continue
			}
			p.mu.RLock()
			skip := p.reclaimed || p.reclaimFencing || p.frozen || p.freezeFencing
			p.mu.RUnlock()
			if skip || p.poolMeta().State == pebblepool.StateFrozen {
				continue
			}
			var cerr error
			func() {
				p.gcMu.Lock()
				defer p.gcMu.Unlock()
				if p.retired.Load() || p.qv2 == nil {
					return
				}
				p.mu.RLock()
				skipLocked := p.reclaimed || p.reclaimFencing || p.frozen || p.freezeFencing
				p.mu.RUnlock()
				if skipLocked || p.poolMeta().State == pebblepool.StateFrozen {
					return
				}
				cancelSeq := p.pendingColdCancelSeq.Load()
				ckptBefore := uint64(p.qv2.CheckpointSeq())
				_, cerr = p.qv2.Checkpoint(ctx)
				if cerr == nil && cancelSeq > ckptBefore && g.clock != nil {
					p.lastPreGCCancelCkptMono.Store(int64(g.clock.MonoNow()))
					p.hasPreGCCancelCkpt.Store(true)
				}
			}()
			if cerr != nil {
				if p.retired.Load() ||
					errors.Is(cerr, pebblepool.ErrPartitionFrozen) ||
					errors.Is(cerr, pebblepool.ErrPartitionDeleted) ||
					errors.Is(cerr, pebblepool.ErrClosed) ||
					errors.Is(cerr, coldstore.ErrClosed) ||
					errors.Is(cerr, coldlog.ErrClosed) ||
					errors.Is(cerr, stqueue.ErrClosed) {
					continue
				}
				g.observeColdErr(cerr)
				if firstErr == nil {
					firstErr = cerr
				}
			}
		}
		return nil
	})
	if err != nil {
		return mapQueueGroupErr(err)
	}
	return firstErr
}

// RunColdGC runs one online coldlog garbage-collection and compaction tick
// across all non-frozen, non-reclaimed partitions on this replica (both
// primaries and followers). Pebble flushes required before physical segment
// recycling are coalesced into a single shared DB flush per group tick.
func (g *QueueGroup) RunColdGC(ctx context.Context, sealIdleAge time.Duration) (coldstore.MaintenanceGCStats, error) {
	if g == nil || g.rt == nil || g.rt.Closed() {
		return coldstore.MaintenanceGCStats{}, engine.ErrEngineClosed
	}
	if ctx == nil {
		ctx = context.Background()
	}
	var (
		total    coldstore.MaintenanceGCStats
		firstErr error
	)
	recordErr := func(e error) {
		if e == nil || errors.Is(e, coldstore.ErrClosed) || errors.Is(e, coldlog.ErrClosed) || errors.Is(e, pebblepool.ErrPartitionFrozen) {
			return
		}
		g.observeColdErr(e)
		if firstErr == nil {
			firstErr = e
		}
	}
	// Trigger an early per-partition checkpoint before GC only for active
	// partitions whose Single-Cut overlay reached the threshold (default 64,000
	// entries, ~3-6 MiB), that are under recoverable space pressure, or that
	// drained completely to 0 cold items with sealed coldlog segments awaiting
	// recycle. Active siblings with live cold items below threshold skip
	// pre-GC checkpointing, and idle ticks (PendingCutSize == 0) remain O(1).
	if candidates := g.preGCCheckpointCandidates(); len(candidates) > 0 {
		if cerr := g.preGCCheckpointPartitions(ctx, candidates); cerr != nil {
			recordErr(cerr)
		}
	}
	relocateIdleAge := 10 * time.Second
	if isRecoverableSpacePressureErr(g.UnhealthyError()) {
		// Under ENOSPC/EDQUOT pressure, compact sparse segments immediately
		// without waiting for the normal 10s drain cooldown.
		relocateIdleAge = 0
	}
	err := g.rt.WithEngine(func(shard.Engine) error {
		var needFinalize []*queueGroupPartition
		for _, p := range g.sortedPartitionsSnapshot() {
			if ctx.Err() != nil {
				return ctx.Err()
			}
			if p.retired.Load() || p.coldStore == nil {
				continue
			}
			p.mu.RLock()
			skip := p.reclaimed || p.frozen || p.freezeFencing
			p.mu.RUnlock()
			if skip {
				continue
			}
			var (
				st   coldstore.MaintenanceGCStats
				gerr error
			)
			func() {
				p.gcMu.Lock()
				defer p.gcMu.Unlock()
				if p.retired.Load() || p.coldStore == nil {
					return
				}
				p.mu.RLock()
				skipLocked := p.reclaimed || p.frozen || p.freezeFencing
				p.mu.RUnlock()
				if skipLocked {
					return
				}
				p.coldGCDirty.Store(false)
				st, gerr = p.coldStore.RunMaintenanceGC(ctx, coldstore.MaintenanceGCConfig{
					SealIdleAge:     sealIdleAge,
					RelocateIdleAge: relocateIdleAge,
					DeferFlush:      true,
				})
				if gerr != nil || st.SealedByAge > 0 || st.RecycledSegments > 0 || st.RelocatedSegments > 0 || st.DeferredRelocations > 0 || st.SweptWindowedBulkRows > 0 || st.PendingWindowedBulkSweep || st.NeedsFlush {
					p.coldGCDirty.Store(true)
				}
			}()
			total.SealedByAge += st.SealedByAge
			total.RecycledSegments += st.RecycledSegments
			total.RelocatedSegments += st.RelocatedSegments
			total.DeferredRelocations += st.DeferredRelocations
			total.RelocatedLiveBytes += st.RelocatedLiveBytes
			total.FreedBytes += st.FreedBytes
			total.SweptWindowedBulkRows += st.SweptWindowedBulkRows
			if st.PendingWindowedBulkSweep {
				total.PendingWindowedBulkSweep = true
			}
			if st.NeedsFlush && !p.retired.Load() {
				needFinalize = append(needFinalize, p)
			}
			recordErr(gerr)
		}

		if len(needFinalize) == 0 || ctx.Err() != nil {
			return ctx.Err()
		}

		// Phase 2: coalesce dirty-apply flush cuts across all partitions that
		// queued deferred recycles into a single shared DB flush.
		type flushCut struct {
			p   *queueGroupPartition
			tok coldstore.ExternalFlushToken
		}
		cuts := make([]flushCut, 0, len(needFinalize))
		readyParts := make([]*queueGroupPartition, 0, len(needFinalize))
		cutsEnded := false
		defer func() {
			if !cutsEnded {
				abortErr := errors.New("cluster: coalesced cold GC flush aborted")
				for _, c := range cuts {
					c.p.coldStore.EndExternalFlush(c.tok, abortErr)
				}
			}
		}()

		for _, p := range needFinalize {
			if ctx.Err() != nil {
				return ctx.Err()
			}
			if p.retired.Load() || p.coldStore == nil {
				continue
			}
			p.mu.RLock()
			skip := p.reclaimed || p.frozen || p.freezeFencing
			p.mu.RUnlock()
			if skip {
				continue
			}
			tok, berr := p.coldStore.BeginExternalFlush(ctx)
			if berr != nil {
				recordErr(berr)
				continue
			}
			cuts = append(cuts, flushCut{p: p, tok: tok})
			readyParts = append(readyParts, p)
		}

		var flushErr error
		if len(cuts) > 0 {
			if g.pebbleDB != nil {
				flushErr = g.pebbleDB.FlushContext(ctx)
			} else if g.memDB != nil {
				flushErr = g.memDB.FlushContext(ctx)
			}
		}
		cutsEnded = true
		for _, c := range cuts {
			c.p.coldStore.EndExternalFlush(c.tok, flushErr)
		}
		if flushErr != nil {
			recordErr(flushErr)
			return nil
		}

		// Phase 3: physically unlink deferred recycled segments now that the
		// single coalesced DB flush has made all index deletes durable.
		for _, p := range readyParts {
			if ctx.Err() != nil {
				return ctx.Err()
			}
			if p.retired.Load() || p.coldStore == nil {
				continue
			}
			var (
				finSt coldstore.MaintenanceGCStats
				ferr  error
			)
			func() {
				p.gcMu.Lock()
				defer p.gcMu.Unlock()
				if p.retired.Load() || p.coldStore == nil {
					return
				}
				p.mu.RLock()
				skipLocked := p.reclaimed || p.frozen || p.freezeFencing
				p.mu.RUnlock()
				if skipLocked {
					return
				}
				finSt, ferr = p.coldStore.FinalizeRecycledSegments(ctx)
				if ferr != nil || finSt.RecycledSegments > 0 || finSt.NeedsFlush {
					p.coldGCDirty.Store(true)
				}
			}()
			total.RecycledSegments += finSt.RecycledSegments
			total.FreedBytes += finSt.FreedBytes
			if finSt.NeedsFlush {
				total.NeedsFlush = true
			}
			recordErr(ferr)
		}
		return nil
	})
	if err != nil {
		return total, mapQueueGroupErr(g.observeColdErr(err))
	}
	return total, firstErr
}

// HasSealedColdSegments reports whether any live partition in this QueueGroup
// currently has at least one sealed coldlog segment eligible for scrubbing.
func (g *QueueGroup) HasSealedColdSegments() bool {
	if g == nil || g.rt == nil || g.rt.Closed() || g.scrubInterval < 0 {
		return false
	}
	for _, p := range g.sortedPartitionsSnapshot() {
		if p.retired.Load() || p.coldLog == nil {
			continue
		}
		p.mu.RLock()
		skip := p.reclaimed || p.frozen || p.freezeFencing
		p.mu.RUnlock()
		if skip {
			continue
		}
		for _, seg := range p.coldLog.ListSegments() {
			if seg.Sealed {
				return true
			}
		}
	}
	return false
}

// MaybeScrubColdSegments runs one budgeted background coldlog segment scrub
// pass when the configured scrub interval has elapsed since the previous pass.
func (g *QueueGroup) MaybeScrubColdSegments(ctx context.Context) (coldlog.ScrubResult, error) {
	if g == nil || g.rt == nil || g.rt.Closed() || g.scrubInterval < 0 {
		return coldlog.ScrubResult{}, nil
	}
	now := int64(g.clock.MonoNow())
	last := g.lastScrubMono.Load()
	if now-last < int64(g.scrubInterval) {
		return coldlog.ScrubResult{}, nil
	}
	if !g.lastScrubMono.CompareAndSwap(last, now) {
		return coldlog.ScrubResult{}, nil
	}
	return g.ScrubColdSegments(ctx, g.scrubBudgetBytes)
}

// ScrubColdSegments incrementally CRC-verifies sealed coldlog segments across
// mounted partitions within budgetBytes, advancing round-robin across ticks and
// observing any corruption error through observeColdErr.
func (g *QueueGroup) ScrubColdSegments(ctx context.Context, budgetBytes int64) (coldlog.ScrubResult, error) {
	if g == nil || g.rt == nil || g.rt.Closed() {
		return coldlog.ScrubResult{}, engine.ErrEngineClosed
	}
	if ctx == nil {
		ctx = context.Background()
	}
	if budgetBytes <= 0 {
		budgetBytes = coldlog.DefaultScrubBudgetBytes
	}
	var (
		total    coldlog.ScrubResult
		firstErr error
	)
	err := g.rt.WithEngine(func(shard.Engine) error {
		parts := g.sortedPartitionsSnapshot()
		if len(parts) == 0 {
			return nil
		}
		start := int(g.scrubPartCursor.Add(1)-1) % len(parts)
		remaining := budgetBytes
		for i := range len(parts) {
			if ctx.Err() != nil {
				return ctx.Err()
			}
			if remaining <= 0 {
				break
			}
			p := parts[(start+i)%len(parts)]
			if p.retired.Load() || p.coldLog == nil {
				continue
			}
			p.mu.RLock()
			skip := p.reclaimed || p.frozen || p.freezeFencing
			p.mu.RUnlock()
			if skip {
				continue
			}
			res, serr := p.coldLog.ScrubNextSegment(ctx, remaining)
			if res.BytesRead > 0 || res.RecordsVerified > 0 || res.SegmentCompleted || res.Corrupt {
				total.SegmentID = res.SegmentID
				total.BytesRead += res.BytesRead
				total.RecordsVerified += res.RecordsVerified
				total.Offset = res.Offset
				total.SegmentCompleted = total.SegmentCompleted || res.SegmentCompleted
				total.Corrupt = total.Corrupt || res.Corrupt
				remaining -= res.BytesRead
			}
			if serr != nil && !errors.Is(serr, coldlog.ErrClosed) {
				g.observeColdErr(serr)
				if firstErr == nil {
					firstErr = serr
					total.Err = serr
				}
				if errors.Is(serr, coldlog.ErrColdHalted) || errors.Is(serr, coldlog.ErrCorruptSegment) {
					break
				}
			}
		}
		return nil
	})
	if err != nil {
		return total, mapQueueGroupErr(g.observeColdErr(err))
	}
	return total, firstErr
}

// FlushColdPendingSST flushes pending coldstore deltas into bulk Pebble SSTs
// across all active non-frozen partitions on this replica. Returns true when
// any partition ingested SST keys during this call.
func (g *QueueGroup) FlushColdPendingSST(ctx context.Context) (bool, error) {
	return g.flushColdPendingSST(ctx, false)
}

// FlushColdPendingSSTIfNeeded flushes pending coldstore deltas into bulk Pebble
// SSTs only on active non-frozen partitions whose NeedsSSTFlush() threshold has
// been reached, preserving configured SST batching on periodic maintenance ticks.
func (g *QueueGroup) FlushColdPendingSSTIfNeeded(ctx context.Context) (bool, error) {
	return g.flushColdPendingSST(ctx, true)
}

func (g *QueueGroup) flushColdPendingSST(ctx context.Context, onlyIfNeeded bool) (bool, error) {
	if g == nil || g.rt == nil || g.rt.Closed() {
		return false, engine.ErrEngineClosed
	}
	if ctx == nil {
		ctx = context.Background()
	}
	var (
		flushedAny bool
		firstErr   error
	)
	err := g.rt.WithEngine(func(shard.Engine) error {
		for _, p := range g.sortedPartitionsSnapshot() {
			if ctx.Err() != nil {
				return ctx.Err()
			}
			if p.retired.Load() || p.coldStore == nil {
				continue
			}
			p.mu.RLock()
			skip := p.reclaimed || p.frozen || p.freezeFencing
			p.mu.RUnlock()
			if skip {
				continue
			}
			if onlyIfNeeded && !p.coldStore.NeedsSSTFlush() {
				continue
			}
			var (
				ing  pebblepool.IngestStats
				ferr error
			)
			func() {
				p.gcMu.Lock()
				defer p.gcMu.Unlock()
				if p.retired.Load() || p.coldStore == nil {
					return
				}
				p.mu.RLock()
				skipLocked := p.reclaimed || p.frozen || p.freezeFencing
				p.mu.RUnlock()
				if skipLocked {
					return
				}
				if onlyIfNeeded && !p.coldStore.NeedsSSTFlush() {
					return
				}
				ing, ferr = p.coldStore.FlushPendingSST(ctx)
			}()
			if ing.KeyCount > 0 || ing.BytesWritten > 0 {
				flushedAny = true
			}
			if ferr != nil && !errors.Is(ferr, coldstore.ErrClosed) && !errors.Is(ferr, coldlog.ErrClosed) {
				g.observeColdErr(ferr)
				if firstErr == nil {
					firstErr = ferr
				}
			}
		}
		return nil
	})
	if err != nil {
		return flushedAny, mapQueueGroupErr(g.observeColdErr(err))
	}
	return flushedAny, firstErr
}

// coldReadCountingFS wraps a partition sys.FileStore to count real coldlog
// segment (seg-*.dat) Pread operations and bytes while preserving PageCacheAdviser
// and Preallocator. mu is a strict leaf lock allowing a pinned old coldlog.Store
// to be atomically re-pointed to its renamed oldDir or an in-memory backup FS
// during a live staging replacement without interrupting concurrent snapshot reads.
type coldReadCountingFS struct {
	mu    sync.RWMutex
	base  sys.FileStore
	group *QueueGroup
}

func (fs *coldReadCountingFS) currentBase() sys.FileStore {
	fs.mu.RLock()
	b := fs.base
	fs.mu.RUnlock()
	return b
}

func (fs *coldReadCountingFS) Open(name string) (sys.File, error) {
	fs.mu.RLock()
	f, err := fs.base.Open(name)
	fs.mu.RUnlock()
	if err != nil {
		return nil, err
	}
	if !strings.HasPrefix(name, "seg-") || !strings.HasSuffix(name, ".dat") {
		return f, nil
	}
	return &coldReadCountingFile{File: f, group: fs.group}, nil
}

func (fs *coldReadCountingFS) Remove(name string) error {
	fs.mu.RLock()
	err := fs.base.Remove(name)
	fs.mu.RUnlock()
	return err
}

func (fs *coldReadCountingFS) Rename(oldName, newName string) error {
	fs.mu.RLock()
	err := fs.base.Rename(oldName, newName)
	fs.mu.RUnlock()
	return err
}

func (fs *coldReadCountingFS) List() ([]string, error) {
	fs.mu.RLock()
	names, err := fs.base.List()
	fs.mu.RUnlock()
	return names, err
}

func (fs *coldReadCountingFS) SyncDir() error {
	fs.mu.RLock()
	err := fs.base.SyncDir()
	fs.mu.RUnlock()
	return err
}

type coldReadCountingFile struct {
	sys.File
	group *QueueGroup
}

func (f *coldReadCountingFile) Pread(p []byte, off int64) (int, error) {
	n, err := f.File.Pread(p, off)
	if n > 0 && f.group != nil {
		f.group.coldReadsTotal.Add(1)
		f.group.coldReadBytesTotal.Add(uint64(n))
	}
	return n, err
}

func (f *coldReadCountingFile) Preallocate(size int64) error {
	if pre, ok := f.File.(sys.Preallocator); ok {
		return pre.Preallocate(size)
	}
	return nil
}

func (f *coldReadCountingFile) AdviseDontNeed(off, length int64) error {
	if adv, ok := f.File.(sys.PageCacheAdviser); ok {
		return adv.AdviseDontNeed(off, length)
	}
	return nil
}

func (g *QueueGroup) checkOverlayBudget(addBytes int64) error {
	limit := g.maxOverlayBytes.Load()
	if limit <= 0 || addBytes <= 0 {
		return nil
	}
	if g.OverlayBytes()+addBytes > limit {
		return stqueue.ErrOverlayFull
	}
	return nil
}

func (g *QueueGroup) noteUnflushedControlLSN(lsn uint64) {
	if lsn == 0 {
		return
	}
	for {
		cur := g.unflushedControlLSN.Load()
		if cur != 0 && cur <= lsn {
			return
		}
		if g.unflushedControlLSN.CompareAndSwap(cur, lsn) {
			return
		}
	}
}

func (g *QueueGroup) clearUnflushedControlThrough(flushedLSN uint64) {
	for {
		cur := g.unflushedControlLSN.Load()
		if cur == 0 || cur > flushedLSN {
			return
		}
		if g.unflushedControlLSN.CompareAndSwap(cur, 0) {
			return
		}
	}
}

// WALReclaimFloor returns the minimum non-zero GroupLSN still required in the
// WAL for crash recovery across all mounted partitions and any un-applied
// QueueGroup records. Returns 0 when all mounted state is durably checkpointed.
func (g *QueueGroup) WALReclaimFloor() uint64 {
	var floor uint64
	minNZ := func(a, b uint64) uint64 {
		if a == 0 {
			return b
		}
		if b == 0 {
			return a
		}
		if a < b {
			return a
		}
		return b
	}

	g.applyQMu.Lock()
	if len(g.applyQueue) > 0 {
		floor = minNZ(floor, g.applyQueue[0].lsn)
	}
	g.applyQMu.Unlock()

	if ctrlLSN := g.unflushedControlLSN.Load(); ctrlLSN > 0 {
		floor = minNZ(floor, ctrlLSN)
	}

	for _, p := range g.sortedPartitionsSnapshot() {
		p.mu.RLock()
		rec := p.reclaimed
		pMin := p.minUncheckpointedGroupLSN
		p.mu.RUnlock()
		if rec {
			continue
		}
		floor = minNZ(floor, pMin)
		if p.qv2 != nil {
			floor = minNZ(floor, p.qv2.WALReclaimFloor())
		}
	}
	return floor
}

// Checkpoint flushes and checkpoints all mounted partitions (coldstore,
// sealed coldlog segments, queuev2 checkpoint files, and pebblepool) and
// returns the highest GroupLSN durably covered across the group.
func (g *QueueGroup) Checkpoint(ctx context.Context) (uint64, error) {
	if ctx == nil {
		ctx = context.Background()
	}
	if err := ctx.Err(); err != nil {
		return 0, contextCauseOrErr(ctx)
	}
	if g.rt.Closed() {
		return 0, engine.ErrEngineClosed
	}
	if uerr := g.rt.UnhealthyError(); uerr != nil && !isRecoverableSpacePressureErr(uerr) {
		return 0, uerr
	}
	var covered uint64
	err := g.rt.WithEnginePinned(true, func(shard.Engine) error {
		var cerr error
		covered, cerr = g.checkpointAllPartitions(ctx)
		return cerr
	})
	if err != nil {
		return 0, mapQueueGroupErr(g.observeColdErr(err))
	}
	return covered, nil
}

func (g *QueueGroup) checkpointAllPartitions(ctx context.Context) (uint64, error) {
	if ctx == nil {
		ctx = context.Background()
	}
	g.EvictExpiredMigrationSessions()

	// Serialize checkpoint file and sidecar writes (queue_v2_checkpoint.bin and
	// qgroup_ckpt.bin) against staged partition directory swaps and deferred
	// reclaimed directory removals (snapImportMu.Lock). Strictly below
	// RuntimeReclaim and strictly above QueueGroupPartGC/QueueColdGate/PebblePool.
	g.snapImportMu.RLock()
	defer g.snapImportMu.RUnlock()

	lsn := g.appliedGroupLSN.Load()
	parts := g.sortedPartitionsSnapshot()
	type ckptRecord struct {
		p             *queueGroupPartition
		ckptLSN       uint64
		ckptSeq       partition.PartitionSeq
		coldLogDigest uint64
		hasCkpt       bool
	}
	recs := make([]ckptRecord, 0, len(parts))
	// the WAL floor moves to the group LSN.  a partition whose checkpoint
	// contains all of its records must save that LSN too, else recovery finds a
	// gap in the WAL and deletes the state of the group.
	coveredLSN := func(ckptLSN uint64, ckptSeq, appliedSeq partition.PartitionSeq) uint64 {
		if ckptSeq >= appliedSeq {
			return max(ckptLSN, lsn)
		}
		return ckptLSN
	}
	for _, p := range parts {
		if p.retired.Load() {
			continue
		}
		p.mu.RLock()
		rec := p.reclaimed
		frozen := p.frozen || p.freezeFencing
		partAppliedLSN := p.lastAppliedGroupLSN
		partAppliedSeq := p.appliedPartSeq
		clDigest := p.coldLogDigest
		p.mu.RUnlock()
		if rec || p.qv2 == nil {
			continue
		}
		if frozen || p.poolMeta().State == pebblepool.StateFrozen {
			// FreezePartition already durably checkpointed p.qv2 before entering
			// StateFrozen. When p.qv2 pins no WAL records, record the durable
			// CheckpointSeq (never ahead of queue_v2_checkpoint.bin) and clear
			// minUncheckpointedGroupLSN after flushDBContext.
			if p.qv2.WALReclaimFloor() == 0 {
				ckptSeq := p.qv2.CheckpointSeq()
				ckptLSN := partAppliedLSN
				if ckptLSN == 0 && lsn > 0 {
					ckptLSN = lsn
				}
				if ckptSeq < partAppliedSeq {
					if qv2WAL := p.qv2.Stats().CheckpointSeq; qv2WAL == 0 && partAppliedSeq > 0 {
						ckptLSN = 0
					}
				}
				recs = append(recs, ckptRecord{
					p:             p,
					ckptLSN:       coveredLSN(ckptLSN, ckptSeq, partAppliedSeq),
					ckptSeq:       ckptSeq,
					coldLogDigest: clDigest,
					hasCkpt:       true,
				})
			}
			continue
		}
		// Hold p.gcMu across p.qv2.Checkpoint so checkpointAllPartitions cannot
		// commit a Single-Cut to Pebble or rewrite queue_v2_checkpoint.bin
		// between PinSnapshotWithHandle / ReadPartitionSnapshotChunk's
		// readQueuePartCheckpointData and NewSnapshot calls.
		var (
			info queueengine.CheckpointInfo
			err  error
			skip bool
		)
		func() {
			p.gcMu.Lock()
			defer p.gcMu.Unlock()
			if p.retired.Load() || p.qv2 == nil {
				skip = true
				return
			}
			info, err = p.qv2.Checkpoint(ctx)
		}()
		if skip {
			continue
		}
		if err != nil {
			if p.retired.Load() {
				continue
			}
			if errors.Is(err, pebblepool.ErrPartitionFrozen) {
				if p.qv2.WALReclaimFloor() == 0 {
					ckptSeq := p.qv2.CheckpointSeq()
					ckptLSN := partAppliedLSN
					if ckptLSN == 0 && lsn > 0 {
						ckptLSN = lsn
					}
					recs = append(recs, ckptRecord{
						p:             p,
						ckptLSN:       coveredLSN(ckptLSN, ckptSeq, partAppliedSeq),
						ckptSeq:       ckptSeq,
						coldLogDigest: clDigest,
						hasCkpt:       true,
					})
				}
				continue
			}
			return 0, g.observeColdErr(err)
		}
		ckptSeq := info.CheckpointSeq
		ckptLSN := partAppliedLSN
		if ckptLSN == 0 && lsn > 0 {
			ckptLSN = lsn
		}
		if ckptSeq < partAppliedSeq {
			ckptLSN = min(ckptLSN, info.CheckpointWALSeq)
		}
		recs = append(recs, ckptRecord{
			p:             p,
			ckptLSN:       coveredLSN(ckptLSN, ckptSeq, partAppliedSeq),
			ckptSeq:       ckptSeq,
			coldLogDigest: clDigest,
			hasCkpt:       true,
		})
	}
	// Flush Pebble / MemDB before writing qgroup_ckpt.bin so crash recovery
	// never observes a checkpoint sidecar ahead of durable Pebble state.
	flushedLSN, err := g.flushDBContext(ctx)
	if err != nil {
		g.recordFlushStats(err)
		return 0, err
	}
	g.flushErrWarn.Succeed()

	for _, r := range recs {
		if !r.hasCkpt || r.p.retired.Load() {
			continue
		}
		if r.p.partFS != nil {
			if _, err := r.p.writeCkptMeta(r.ckptLSN, r.ckptSeq, r.coldLogDigest, false, false); err != nil {
				if r.p.retired.Load() {
					continue
				}
				return 0, err
			}
		}
		r.p.mu.Lock()
		if r.ckptLSN > r.p.ckptGroupLSN {
			r.p.ckptGroupLSN = r.ckptLSN
		}
		if r.ckptSeq > r.p.ckptPartSeq {
			r.p.ckptPartSeq = r.ckptSeq
		}
		if r.p.minUncheckpointedGroupLSN != 0 && r.p.minUncheckpointedGroupLSN <= r.ckptLSN {
			if r.p.lastAppliedGroupLSN <= r.ckptLSN {
				r.p.minUncheckpointedGroupLSN = 0
			} else {
				r.p.minUncheckpointedGroupLSN = r.ckptLSN + 1
			}
		}
		r.p.mu.Unlock()
	}

	covered := min(lsn, flushedLSN)
	if floor := g.WALReclaimFloor(); floor > 0 && floor-1 < covered {
		covered = floor - 1
	}
	// a partition that cannot save its last record now also needs its
	// qgroup_ckpt.bin at covered.  else recovery finds a gap in the WAL and deletes
	// the state of the group.
	if err := raiseCkptMeta(g.sortedPartitionsSnapshot(), covered); err != nil {
		return 0, err
	}
	return covered, nil
}

// -----------------------------------------------------------------------------
// Partition Management & Access Control
// -----------------------------------------------------------------------------

func (g *QueueGroup) partition(partID partition.PartitionID) *queueGroupPartition {
	g.mu.RLock()
	p := g.partitions[partID]
	g.mu.RUnlock()
	return p
}

func (g *QueueGroup) sortedPartitionsSnapshot() []*queueGroupPartition {
	g.mu.RLock()
	out := make([]*queueGroupPartition, 0, len(g.partitions))
	for _, p := range g.partitions {
		out = append(out, p)
	}
	g.mu.RUnlock()
	slices.SortFunc(out, func(a, b *queueGroupPartition) int {
		if a.partID < b.partID {
			return -1
		}
		if a.partID > b.partID {
			return 1
		}
		return 0
	})
	return out
}

func (g *QueueGroup) migMuFor(partID partition.PartitionID) *sync.Mutex {
	g.mu.Lock()
	defer g.mu.Unlock()
	if g.partOpLocks == nil {
		g.partOpLocks = make(map[partition.PartitionID]*sync.Mutex)
	}
	m := g.partOpLocks[partID]
	if m == nil {
		m = &sync.Mutex{}
		g.partOpLocks[partID] = m
	}
	return m
}

func (g *QueueGroup) reclaimedBelowFor(partID partition.PartitionID) partition.OwnershipEpoch {
	g.mu.RLock()
	ep := g.reclaimedBelow[partID]
	g.mu.RUnlock()
	return ep
}

func (g *QueueGroup) recordReclaimedBelow(partID partition.PartitionID, epoch partition.OwnershipEpoch) {
	if !partID.Valid() || !epoch.Valid() {
		return
	}
	g.mu.Lock()
	if g.reclaimedBelow == nil {
		g.reclaimedBelow = make(map[partition.PartitionID]partition.OwnershipEpoch)
	}
	if epoch > g.reclaimedBelow[partID] {
		g.reclaimedBelow[partID] = epoch
	}
	g.mu.Unlock()
}

func (g *QueueGroup) cpActivatedEpochFor(partID partition.PartitionID) partition.OwnershipEpoch {
	g.mu.RLock()
	ep := g.cpActivatedEpochs[partID]
	g.mu.RUnlock()
	return ep
}

func (g *QueueGroup) recordCPActivatedEpoch(partID partition.PartitionID, epoch partition.OwnershipEpoch) {
	if !partID.Valid() || !epoch.Valid() {
		return
	}
	g.mu.Lock()
	if g.cpActivatedEpochs == nil {
		g.cpActivatedEpochs = make(map[partition.PartitionID]partition.OwnershipEpoch)
	}
	if epoch > g.cpActivatedEpochs[partID] {
		g.cpActivatedEpochs[partID] = epoch
	}
	g.mu.Unlock()
}

func (g *QueueGroup) clearCPActivatedEpoch(partID partition.PartitionID) {
	g.mu.Lock()
	delete(g.cpActivatedEpochs, partID)
	g.mu.Unlock()
}

func (g *QueueGroup) cpKnownEpochFor(partID partition.PartitionID) partition.OwnershipEpoch {
	g.mu.RLock()
	ep := g.cpKnownEpochs[partID]
	g.mu.RUnlock()
	return ep
}

func (g *QueueGroup) recordCPKnownEpoch(partID partition.PartitionID, epoch partition.OwnershipEpoch) {
	if !partID.Valid() || !epoch.Valid() {
		return
	}
	g.mu.Lock()
	if g.cpKnownEpochs == nil {
		g.cpKnownEpochs = make(map[partition.PartitionID]partition.OwnershipEpoch)
	}
	if epoch > g.cpKnownEpochs[partID] {
		g.cpKnownEpochs[partID] = epoch
	}
	g.mu.Unlock()
}

// MarkCPActivated records that the control plane has durably committed
// OwnerActivated == true for (partID, epoch) on this group.
func (g *QueueGroup) MarkCPActivated(partID partition.PartitionID, epoch partition.OwnershipEpoch) {
	if !partID.Valid() || !epoch.Valid() {
		return
	}
	g.recordCPKnownEpoch(partID, epoch)
	g.recordCPActivatedEpoch(partID, epoch)
	if p := g.partition(partID); p != nil {
		activatedNow := false
		p.mu.Lock()
		if !p.reclaimed && epoch > p.cpActivatedEpoch {
			p.cpActivatedEpoch = epoch
			p.stateGen.Add(1)
			activatedNow = p.active && !p.frozen && !p.freezeFencing
		}
		p.mu.Unlock()
		if activatedNow {
			g.refreshPriorityParts()
			p.signalWake()
			if g.Role() == queueengine.RolePrimary && g.rt != nil && !g.rt.Fenced() {
				g.syncPartitionReadyIntoHub(p)
			}
		}
	}
}

// PartitionForAccess validates partition hosting, active/CP-activated status,
// freeze fencing, and OwnershipEpoch for a client read or write.
func (g *QueueGroup) PartitionForAccess(
	partID partition.PartitionID,
	reqEpoch partition.OwnershipEpoch,
	isWrite bool,
) (*queueGroupPartition, qPartReadToken, error) {
	return g.partitionForAccessContext(context.Background(), partID, reqEpoch, isWrite)
}

func (g *QueueGroup) partitionForAccessContext(
	ctx context.Context,
	partID partition.PartitionID,
	reqEpoch partition.OwnershipEpoch,
	isWrite bool,
) (*queueGroupPartition, qPartReadToken, error) {
	if ctx == nil {
		ctx = context.Background()
	}
	if err := ctx.Err(); err != nil {
		return nil, qPartReadToken{}, contextCauseOrErr(ctx)
	}
	if !partID.Valid() {
		return nil, qPartReadToken{}, ErrPartNotFound
	}
	part := g.partition(partID)
	if part == nil {
		if reqEpoch.Valid() && reqEpoch < g.reclaimedBelowFor(partID) {
			return nil, qPartReadToken{}, ErrPartReclaimed
		}
		return nil, qPartReadToken{}, ErrPartNotFound
	}
	for {
		if err := ctx.Err(); err != nil {
			return nil, qPartReadToken{}, contextCauseOrErr(ctx)
		}
		part.mu.RLock()
		if part.reclaimed || part.reclaimFencing {
			part.mu.RUnlock()
			return nil, qPartReadToken{}, ErrPartReclaimed
		}
		if part.freezeFencing || part.frozen {
			part.mu.RUnlock()
			return nil, qPartReadToken{}, ErrPartFrozen
		}
		if !part.active || !part.localEpoch.Valid() {
			part.mu.RUnlock()
			return nil, qPartReadToken{}, ErrPartFutureEpoch
		}
		if err := mapPartEpochErr(partition.ValidateOwner(reqEpoch, part.localEpoch)); err != nil {
			part.mu.RUnlock()
			return nil, qPartReadToken{}, err
		}
		if part.cpActivatedEpoch < part.localEpoch {
			part.mu.RUnlock()
			return nil, qPartReadToken{}, ErrPartFutureEpoch
		}
		engineBehind := part.qv2 != nil && part.qv2.OwnershipEpoch() < part.localEpoch
		tok := qPartReadToken{
			epoch:    part.localEpoch,
			stateGen: part.stateGen.Load(),
		}
		part.mu.RUnlock()
		if engineBehind && g.Role() == queueengine.RolePrimary && !g.rt.Fenced() && !g.rt.Wiping() {
			if err := g.ensureEngineEpochReady(ctx, part); err != nil {
				return nil, qPartReadToken{}, err
			}
			continue
		}
		_ = isWrite
		return part, tok, nil
	}
}

// SyncPartitionsFromTable synchronizes hosted queue partitions and monotonic
// cpActivatedEpoch / cpKnownEpoch state from a control-plane routing table.
func (g *QueueGroup) SyncPartitionsFromTable(tbl *Table) error {
	if tbl == nil || g.rt == nil {
		return nil
	}
	err := g.rt.WithEnginePinned(false, func(shard.Engine) error {
		hasQueuePartitions := false
		for _, row := range tbl.Partitions {
			if row.Kind == ShardKindQueue {
				hasQueuePartitions = true
				if row.OwnershipEpoch.Valid() {
					g.recordCPKnownEpoch(row.PartitionID, row.OwnershipEpoch)
				}
			}
		}
		if !hasQueuePartitions {
			// Routing tables without explicit ShardKindQueue PartitionRows host one
			// default logical partition per QueueGroup (using defaultQueuePartitionIDForGroup).
			if sr, ok := tbl.Shard(g.groupID); ok && sr.Kind == ShardKindQueue {
				defaultID := defaultQueuePartitionIDForGroup(g.groupID)
				initEpoch := partition.OwnershipEpoch(1)
				if g.reclaimedBelowFor(defaultID) > initEpoch {
					return nil
				}
				g.recordCPKnownEpoch(defaultID, initEpoch)
				g.recordCPActivatedEpoch(defaultID, initEpoch)
				created, err := g.ensurePartition(context.Background(), defaultID, initEpoch, true, initEpoch)
				if errors.Is(err, ErrPartReclaimed) {
					return nil
				}
				if err != nil {
					return err
				}
				if created != nil {
					created.mu.Lock()
					wasActive := created.active && !created.frozen && !created.freezeFencing && created.cpActivatedEpoch >= created.localEpoch
					if !created.reclaimed && initEpoch > created.cpActivatedEpoch {
						created.cpActivatedEpoch = initEpoch
						created.stateGen.Add(1)
					}
					if !created.reclaimed && !created.active && !created.frozen && initEpoch == created.localEpoch {
						created.active = true
						created.stateGen.Add(1)
					}
					nowActive := created.active && !created.frozen && !created.freezeFencing && created.cpActivatedEpoch >= created.localEpoch
					created.mu.Unlock()
					if nowActive != wasActive {
						g.refreshPriorityParts()
					}
					if !wasActive && nowActive && g.Role() == queueengine.RolePrimary && !g.rt.Fenced() {
						g.syncPartitionReadyIntoHub(created)
						created.signalWake()
					}
				}
			}
			return nil
		}

		rows := tbl.PartitionsForGroup(g.groupID)
		ownedQ := make(map[partition.PartitionID]PartitionRow, len(rows))
		for _, row := range rows {
			if row.Kind != ShardKindQueue {
				continue
			}
			if row.OwnershipEpoch < g.reclaimedBelowFor(row.PartitionID) {
				continue
			}
			ownedQ[row.PartitionID] = row
			if row.OwnerActivated {
				g.recordCPActivatedEpoch(row.PartitionID, row.OwnershipEpoch)
			}

			existing := g.partition(row.PartitionID)
			if existing == nil {
				if row.OwnershipEpoch > 1 && g.Role() != queueengine.RolePrimary {
					// each epoch after the first has control records in the group
					// WAL.  an empty partition at the table epoch makes this
					// follower skip those records as stale, and it then joins the
					// in-sync set without the imported jobs.
					continue
				}
				var cpEp partition.OwnershipEpoch
				if row.OwnerActivated {
					cpEp = row.OwnershipEpoch
				}
				created, err := g.ensurePartition(context.Background(), row.PartitionID, row.OwnershipEpoch, row.OwnerActivated, cpEp)
				if errors.Is(err, ErrPartReclaimed) {
					continue
				}
				if err != nil {
					return err
				}
				if row.OwnerActivated && created != nil && created.isActiveForReady() && g.Role() == queueengine.RolePrimary && !g.rt.Fenced() {
					g.syncPartitionReadyIntoHub(created)
					created.signalWake()
				}
				continue
			}

			existing.mu.Lock()
			clearCachedCP := false
			becameActive := false
			deactivated := false
			if !existing.reclaimed {
				if row.OwnerActivated {
					wasActive := existing.active && !existing.frozen && !existing.freezeFencing && existing.cpActivatedEpoch >= existing.localEpoch
					if row.OwnershipEpoch > existing.cpActivatedEpoch {
						existing.cpActivatedEpoch = row.OwnershipEpoch
						existing.stateGen.Add(1)
					}
					if !existing.active && !existing.frozen && row.OwnershipEpoch == existing.localEpoch {
						existing.active = true
						existing.stateGen.Add(1)
					}
					nowActive := existing.active && !existing.frozen && !existing.freezeFencing && existing.cpActivatedEpoch >= existing.localEpoch
					becameActive = !wasActive && nowActive
				} else if row.OwnershipEpoch >= existing.localEpoch {
					clearCachedCP = true
					if existing.cpActivatedEpoch != 0 {
						existing.cpActivatedEpoch = 0
						existing.stateGen.Add(1)
						deactivated = true
					}
				}
			}
			existing.mu.Unlock()
			if clearCachedCP {
				g.clearCPActivatedEpoch(row.PartitionID)
			}
			if deactivated || becameActive {
				g.refreshPriorityParts()
			}
			if deactivated {
				existing.clearClaimReplay()
				g.evictPartitionFromReadyHub(existing.partID, existing)
			} else if becameActive {
				existing.signalWake()
				if g.Role() == queueengine.RolePrimary && !g.rt.Fenced() {
					g.syncPartitionReadyIntoHub(existing)
				}
			}
		}

		for _, p := range g.sortedPartitionsSnapshot() {
			if _, isOwned := ownedQ[p.partID]; isOwned {
				continue
			}
			g.clearCPActivatedEpoch(p.partID)
			deactivated := false
			p.mu.Lock()
			if p.cpActivatedEpoch != 0 {
				p.cpActivatedEpoch = 0
				p.stateGen.Add(1)
				deactivated = true
			}
			p.mu.Unlock()
			if deactivated {
				g.refreshPriorityParts()
				p.clearClaimReplay()
				g.evictPartitionFromReadyHub(p.partID, p)
			}
		}
		return nil
	})
	if errors.Is(err, shard.ErrClosed) || errors.Is(err, shard.ErrFenced) || errors.Is(err, shard.ErrNeedsCatchup) {
		return nil
	}
	return err
}

func (g *QueueGroup) partColdLogDir(partID partition.PartitionID) string {
	return filepath.Join(g.cfg.ColdLogDir, fmt.Sprintf("part-%d", partID))
}

func (g *QueueGroup) noteKnownColdLogPart(partID partition.PartitionID) {
	if !partID.Valid() {
		return
	}
	g.mu.Lock()
	if g.knownColdLogParts == nil {
		g.knownColdLogParts = make(map[partition.PartitionID]struct{})
	}
	g.knownColdLogParts[partID] = struct{}{}
	g.mu.Unlock()
}

func (g *QueueGroup) openPartColdLogFS(partID partition.PartitionID) (sys.FileStore, error) {
	g.noteKnownColdLogPart(partID)
	if g.cfg.ColdLogFSFactory != nil {
		return g.cfg.ColdLogFSFactory(partID)
	}
	dir := g.partColdLogDir(partID)
	return sys.NewOSFileStore(dir)
}

func (g *QueueGroup) removePartColdLogDir(partID partition.PartitionID) error {
	if g.cfg.ColdLogRemoveFS != nil {
		if err := g.cfg.ColdLogRemoveFS(partID); err != nil {
			return err
		}
	}
	if g.cfg.ColdLogFSFactory != nil {
		fs, err := g.cfg.ColdLogFSFactory(partID)
		if err == nil && fs != nil {
			names, lerr := fs.List()
			if lerr == nil {
				for _, name := range names {
					_ = fs.Remove(name)
				}
				_ = fs.SyncDir()
			}
		}
		return nil
	}
	if g.cfg.ColdLogDir != "" {
		return os.RemoveAll(g.partColdLogDir(partID))
	}
	return nil
}

func (g *QueueGroup) coldLogConfigFor(partID partition.PartitionID, epoch partition.OwnershipEpoch, fs sys.FileStore) coldlog.Config {
	return coldlog.Config{
		FS:                 fs,
		Clock:              g.clock,
		IOPool:             g.cfg.ColdLogIOPool,
		ReadPool:           g.readPool,
		SharedFDCache:      g.cfg.ColdLogSharedFDCache,
		PartitionID:        uint32(partID),
		Epoch:              uint64(epoch),
		SegmentTargetBytes: g.cfg.ColdLogSegmentSize,
		FlushThreshold:     g.cfg.ColdLogFlushBytes,
		DisableAdvise:      g.cfg.ColdLogDisableAdvise,
		RelocationReads:    &g.relocationReads,
		TransferReads:      &g.transferReads,
	}
}

func (g *QueueGroup) openPoolHandle(
	ctx context.Context,
	partID partition.PartitionID,
	epoch partition.OwnershipEpoch,
	createIfMissing bool,
) (*pebblepool.PartitionHandle, *pebblepool.MemPartitionHandle, coldstore.IndexBackend, outbox.PartitionReader, error) {
	if g.pebbleDB != nil {
		var (
			h   *pebblepool.PartitionHandle
			err error
		)
		if createIfMissing {
			h, err = g.pebbleDB.OpenOrCreatePartition(ctx, g.groupID, partID, uint64(epoch))
		} else {
			h, err = g.pebbleDB.OpenPartition(g.groupID, partID)
		}
		if err != nil {
			return nil, nil, nil, nil, err
		}
		return h, nil, coldstore.NewPebbleBackend(h), outbox.NewPebbleReader(h), nil
	}
	if g.memDB != nil {
		var (
			h   *pebblepool.MemPartitionHandle
			err error
		)
		if createIfMissing {
			h, err = g.memDB.OpenOrCreatePartition(ctx, g.groupID, partID, uint64(epoch))
		} else {
			h, err = g.memDB.OpenPartition(g.groupID, partID)
		}
		if err != nil {
			return nil, nil, nil, nil, err
		}
		return nil, h, coldstore.NewMemBackend(h), outbox.NewMemReader(h), nil
	}
	return nil, nil, nil, nil, engine.ErrEngineClosed
}

func (g *QueueGroup) buildPartitionEngines(
	ctx context.Context,
	partID partition.PartitionID,
	epoch partition.OwnershipEpoch,
	ph *pebblepool.PartitionHandle,
	mh *pebblepool.MemPartitionHandle,
	coldIdx coldstore.IndexBackend,
	outboxRdr outbox.PartitionReader,
	part *queueGroupPartition,
) error {
	return g.buildPartitionEnginesWithColdLog(ctx, partID, epoch, ph, mh, coldIdx, outboxRdr, part, nil, nil)
}

func (g *QueueGroup) buildPartitionEnginesWithColdLog(
	ctx context.Context,
	partID partition.PartitionID,
	epoch partition.OwnershipEpoch,
	ph *pebblepool.PartitionHandle,
	mh *pebblepool.MemPartitionHandle,
	coldIdx coldstore.IndexBackend,
	outboxRdr outbox.PartitionReader,
	part *queueGroupPartition,
	reuseCL *coldlog.Store,
	reuseColdFS *coldReadCountingFS,
) error {
	var (
		partFS sys.FileStore
		coldFS *coldReadCountingFS
		cl     *coldlog.Store
		ownsCL bool
		err    error
	)
	if reuseCL != nil && reuseColdFS != nil {
		partFS = reuseColdFS.currentBase()
		coldFS = reuseColdFS
		cl = reuseCL
	} else {
		partFS, err = g.openPartColdLogFS(partID)
		if err != nil {
			return err
		}
		coldFS = &coldReadCountingFS{base: partFS, group: g}
		cl, err = coldlog.Open(g.coldLogConfigFor(partID, epoch, coldFS))
		if err != nil {
			return err
		}
		ownsCL = true
	}
	csCfg := coldstore.Config{
		// maintenance flushes each replica outside the queue commit lock.
		// the hard entry limit still forces a flush if maintenance falls behind.
		SingleCut:             true,
		DeferAutoSSTFlush:     true,
		ColdLog:               cl,
		Index:                 coldIdx,
		Pebble:                ph,
		Mem:                   mh,
		Clock:                 g.clock,
		SpillPoolMaxBytes:     g.cfg.ColdStoreSpillPoolMaxBytes,
		SpillPoolBudget:       g.cfg.ColdStoreSpillPoolBudget,
		SpillPoolNodeMaxBytes: g.cfg.ColdStoreSpillPoolNodeMaxBytes,
		SpillChunkBytes:       g.cfg.ColdStoreSpillChunkBytes,
		DirectColdLeadMS:      g.cfg.ColdStoreDirectColdLeadMS,
		MaxSegmentsPerSST:     g.cfg.ColdStoreMaxSegmentsPerSST,
		MaxSSTDueSpanMS:       g.cfg.ColdStoreMaxSSTDueSpanMS,
	}
	cs, err := coldstore.Open(csCfg)
	if err != nil {
		if ownsCL {
			_ = cl.Close()
		}
		return err
	}

	sink := g.cfg.ReadySink
	if sink == nil && g.readyHub != nil {
		sink = queueGroupReadySink{group: g, part: part, hub: g.readyHub}
	}
	qv2Cfg := queueengine.Config{
		PartitionID:             partID,
		OwnershipEpoch:          epoch,
		Role:                    g.Role(),
		ColdStore:               cs,
		Index:                   coldIdx,
		FS:                      partFS,
		Clock:                   g.clock,
		Logger:                  g.logger,
		ReadySink:               sink,
		Budget:                  g.arenaBudget,
		ArenaMaxBytes:           g.cfg.ArenaMaxBytes,
		HotHeadMaxItems:         g.cfg.HotHeadMaxItems,
		DirectColdLeadMS:        g.cfg.DirectColdLeadMS,
		MaxParkTTLMS:            g.cfg.MaxParkTTLMS,
		DefaultProvisionalTTLMS: g.cfg.DefaultProvisionalTTLMS,
		DefaultLeaseTTLMS:       g.cfg.DefaultLeaseTTLMS,
		ScavengeDropLimit:       g.cfg.ScavengeDropLimit,
		DeferEngineApply:        false,
		StageLocker:             &part.stageMu,
		HasPendingSequentialEnqueue: func(ptr stqueue.PointerKey) bool {
			// a prior enqueue can change the delivery order before the claim
			// applies.  a parallel reader may already have skipped the first item.
			applied := g.appliedGroupLSN.Load()
			return part.pendingPointer(ptr, applied).sequential > applied
		},
		BeforeStage: func(_ context.Context) error {
			return part.syncQv2SeqLocked()
		},
		OnStageEnvelope: func(callCtx context.Context, env partition.MutationEnvelope) (func(context.Context) error, bool, error) {
			return g.stagePrimaryQueueEnvelope(callCtx, part, env)
		},
		OnParkExpiredLag: g.cfg.OnParkExpiredLag,
	}
	qv2, err := queueengine.Open(ctx, qv2Cfg)
	if err != nil {
		_ = cs.Close()
		if ownsCL {
			_ = cl.Close()
		}
		return err
	}
	if g.rt != nil {
		if t := g.rt.Term(); t > 0 {
			qv2.SetShardTerm(t)
		}
	}

	sweepOrphanQGroupCkptTmps(partFS)
	ckptLSN, ckptPartSeq, ckptColdDigest, hasCkptMeta, _ := readQGroupCkptMeta(partFS)
	if qv2.CheckpointSeq() > ckptPartSeq {
		ckptPartSeq = qv2.CheckpointSeq()
	}

	part.partFS = partFS
	part.coldFS = coldFS
	part.coldLog = cl
	g.registerColdFS(cl, coldFS)
	part.coldStore = cs
	part.qv2 = qv2
	part.outboxStaging = outbox.NewStagingQueue(outboxRdr)
	part.ckptGroupLSN = ckptLSN
	part.ckptPartSeq = ckptPartSeq
	part.ckptFileMu.Lock()
	part.lastWrittenCkptLSN = ckptLSN
	part.lastWrittenCkptSeq = ckptPartSeq
	part.ckptMetaExists = hasCkptMeta
	part.ckptFileMu.Unlock()
	if ckptColdDigest != 0 && part.coldLogDigest == 0 {
		part.coldLogDigest = ckptColdDigest
	}
	part.qv2SeqFloor = max(qv2.StagedSeq(), qv2.AppliedSeq())
	return nil
}

func (g *QueueGroup) registerColdFS(cl *coldlog.Store, coldFS *coldReadCountingFS) {
	if cl == nil || coldFS == nil {
		return
	}
	g.mu.Lock()
	if g.coldFSByStore == nil {
		g.coldFSByStore = make(map[*coldlog.Store]*coldReadCountingFS)
	}
	g.coldFSByStore[cl] = coldFS
	g.mu.Unlock()
}

func (g *QueueGroup) unregisterColdFS(cl *coldlog.Store) *coldReadCountingFS {
	if cl == nil {
		return nil
	}
	g.mu.Lock()
	coldFS := g.coldFSByStore[cl]
	delete(g.coldFSByStore, cl)
	g.mu.Unlock()
	return coldFS
}

func (g *QueueGroup) decOpeningPartLocked(partID partition.PartitionID) {
	if n := g.openingParts[partID]; n <= 1 {
		delete(g.openingParts, partID)
	} else {
		g.openingParts[partID] = n - 1
	}
}

func (g *QueueGroup) ensurePartition(
	ctx context.Context,
	partID partition.PartitionID,
	epoch partition.OwnershipEpoch,
	defaultActive bool,
	defaultCPActivatedEpoch partition.OwnershipEpoch,
) (*queueGroupPartition, error) {
	if !partID.Valid() {
		return nil, partition.ErrInvalidPartitionID
	}
	if !epoch.Valid() {
		epoch = 1
	}
	if ctx == nil {
		ctx = context.Background()
	}

	var savedCP partition.OwnershipEpoch
	for {
		g.mu.Lock()
		if waitCh := g.removingPartDirs[partID]; waitCh != nil {
			g.mu.Unlock()
			select {
			case <-waitCh:
				continue
			case <-ctx.Done():
				return nil, contextCauseOrErr(ctx)
			}
		}
		if existing, ok := g.partitions[partID]; ok {
			g.mu.Unlock()
			return existing, nil
		}
		if epoch < g.reclaimedBelow[partID] {
			g.mu.Unlock()
			return nil, ErrPartReclaimed
		}
		savedCP = g.cpActivatedEpochs[partID]
		if g.openingParts == nil {
			g.openingParts = make(map[partition.PartitionID]int)
		}
		g.openingParts[partID]++
		g.mu.Unlock()
		break
	}
	openingRegistered := true
	defer func() {
		if openingRegistered {
			g.mu.Lock()
			g.decOpeningPartLocked(partID)
			g.mu.Unlock()
		}
	}()

	ph, mh, coldIdx, outboxRdr, err := g.openPoolHandle(ctx, partID, epoch, true)
	if err != nil {
		return nil, err
	}
	closePool := func() {
		if ph != nil {
			_ = ph.Close()
		}
		if mh != nil {
			_ = mh.Close()
		}
	}

	var meta pebblepool.PartitionMeta
	if ph != nil {
		meta = ph.Meta()
	} else {
		meta = mh.Meta()
	}
	if meta.ReclaimedBelowEpoch > 0 {
		g.recordReclaimedBelow(partID, partition.OwnershipEpoch(meta.ReclaimedBelowEpoch))
		if epoch < partition.OwnershipEpoch(meta.ReclaimedBelowEpoch) {
			closePool()
			return nil, ErrPartReclaimed
		}
	}
	if !defaultActive && meta.State == pebblepool.StateActive && meta.AppliedPartitionSeq == 0 && meta.AppliedGroupLSN == 0 {
		meta.State = pebblepool.StateStaging
		var merr error
		if ph != nil {
			merr = ph.ApplyControlMeta(meta, 0)
		} else {
			merr = mh.ApplyControlMeta(meta, 0)
		}
		if merr != nil {
			closePool()
			return nil, merr
		}
	}
	effEpoch := partition.OwnershipEpoch(meta.OwnershipEpoch)
	if !effEpoch.Valid() {
		effEpoch = epoch
	}
	frozen := meta.State == pebblepool.StateFrozen
	active := frozen || (meta.State == pebblepool.StateActive && defaultActive)
	cpEp := max(defaultCPActivatedEpoch, savedCP)

	part := &queueGroupPartition{
		partID:              partID,
		group:               g,
		pebbleHandle:        ph,
		memHandle:           mh,
		coldIndex:           coldIdx,
		localEpoch:          effEpoch,
		active:              active,
		cpActivatedEpoch:    cpEp,
		frozen:              frozen,
		freezeFencing:       frozen,
		frozenEpoch:         partition.OwnershipEpoch(meta.FrozenEpoch),
		frozenAtSeq:         partition.PartitionSeq(meta.FrozenAtSeq),
		committedSeq:        partition.PartitionSeq(meta.AppliedPartitionSeq),
		appliedPartSeq:      partition.PartitionSeq(meta.AppliedPartitionSeq),
		lastStagedPartSeq:   partition.PartitionSeq(meta.AppliedPartitionSeq),
		lastAppliedGroupLSN: meta.AppliedGroupLSN,
	}
	if err := g.buildPartitionEngines(ctx, partID, effEpoch, ph, mh, coldIdx, outboxRdr, part); err != nil {
		closePool()
		return nil, err
	}

	g.mu.Lock()
	g.decOpeningPartLocked(partID)
	openingRegistered = false
	if existing, ok := g.partitions[partID]; ok {
		g.mu.Unlock()
		part.closeHandles()
		return existing, nil
	}
	if epoch < g.reclaimedBelow[partID] {
		g.mu.Unlock()
		part.closeHandles()
		return nil, ErrPartReclaimed
	}
	g.partitions[partID] = part
	g.refreshPriorityPartsLocked()
	g.mu.Unlock()

	// Sync role in case SetRole raced with partition registration.
	part.qv2.SetRole(g.Role())
	return part, nil
}

type qPartRollbackState struct {
	localEpoch                partition.OwnershipEpoch
	epochControlLSN           uint64
	active                    bool
	cpActivatedEpoch          partition.OwnershipEpoch
	frozen                    bool
	freezeFencing             bool
	frozenEpoch               partition.OwnershipEpoch
	frozenAtSeq               partition.PartitionSeq
	snapInstalled             bool
	snapEpoch                 partition.OwnershipEpoch
	snapSeq                   partition.PartitionSeq
	stagingTargetGen          uint64
	snapDigest                uint64
	coldLogDigest             uint64
	recovering                bool
	lastStagedPartSeq         partition.PartitionSeq
	committedSeq              partition.PartitionSeq
	appliedPartSeq            partition.PartitionSeq
	ckptGroupLSN              uint64
	ckptPartSeq               partition.PartitionSeq
	lastAppliedGroupLSN       uint64
	minUncheckpointedGroupLSN uint64
}

func (g *QueueGroup) reopenPartitionAfterRollback(
	ctx context.Context,
	partID partition.PartitionID,
	saved qPartRollbackState,
	reuseCL *coldlog.Store,
	reuseColdFS *coldReadCountingFS,
) (*queueGroupPartition, error) {
	ph, mh, coldIdx, outboxRdr, err := g.openPoolHandle(ctx, partID, saved.localEpoch, false)
	if err != nil {
		return nil, err
	}
	closePool := func() {
		if ph != nil {
			_ = ph.Close()
		}
		if mh != nil {
			_ = mh.Close()
		}
	}

	part := &queueGroupPartition{
		partID:                    partID,
		group:                     g,
		pebbleHandle:              ph,
		memHandle:                 mh,
		coldIndex:                 coldIdx,
		localEpoch:                saved.localEpoch,
		epochControlLSN:           saved.epochControlLSN,
		active:                    saved.active,
		cpActivatedEpoch:          max(saved.cpActivatedEpoch, g.cpActivatedEpochFor(partID)),
		frozen:                    saved.frozen,
		freezeFencing:             saved.freezeFencing,
		frozenEpoch:               saved.frozenEpoch,
		frozenAtSeq:               saved.frozenAtSeq,
		snapInstalled:             saved.snapInstalled,
		snapEpoch:                 saved.snapEpoch,
		snapSeq:                   saved.snapSeq,
		stagingTargetGen:          saved.stagingTargetGen,
		snapDigest:                saved.snapDigest,
		coldLogDigest:             saved.coldLogDigest,
		recovering:                saved.recovering,
		lastStagedPartSeq:         saved.lastStagedPartSeq,
		committedSeq:              saved.committedSeq,
		appliedPartSeq:            saved.appliedPartSeq,
		lastAppliedGroupLSN:       saved.lastAppliedGroupLSN,
		minUncheckpointedGroupLSN: saved.minUncheckpointedGroupLSN,
	}
	if err := g.buildPartitionEnginesWithColdLog(ctx, partID, saved.localEpoch, ph, mh, coldIdx, outboxRdr, part, reuseCL, reuseColdFS); err != nil {
		closePool()
		return nil, err
	}
	if part.qv2 != nil && part.qv2.AppliedSeq() < saved.appliedPartSeq {
		part.closeHandlesWithColdLog(reuseCL == nil)
		return nil, fmt.Errorf("cluster: rollback reopened partition %d at applied seq %d < saved %d", partID, part.qv2.AppliedSeq(), saved.appliedPartSeq)
	}
	if saved.ckptGroupLSN > part.ckptGroupLSN {
		part.ckptGroupLSN = saved.ckptGroupLSN
	}
	if saved.ckptPartSeq > part.ckptPartSeq {
		part.ckptPartSeq = saved.ckptPartSeq
	}
	if saved.coldLogDigest != 0 && part.coldLogDigest == 0 {
		part.coldLogDigest = saved.coldLogDigest
	}

	g.mu.Lock()
	old := g.partitions[partID]
	g.partitions[partID] = part
	g.refreshPriorityPartsLocked()
	g.mu.Unlock()

	if old != nil {
		old.closeHandles()
	}
	part.qv2.SetRole(g.Role())
	return part, nil
}

func (g *QueueGroup) reopenPartitionAfterImport(
	ctx context.Context,
	partID partition.PartitionID,
	epoch partition.OwnershipEpoch,
	snapSeq partition.PartitionSeq,
	stagingTargetGen uint64,
	snapDigest uint64,
	coldLogDigest uint64,
	active bool,
) (*queueGroupPartition, error) {
	ph, mh, coldIdx, outboxRdr, err := g.openPoolHandle(ctx, partID, epoch, false)
	if err != nil {
		return nil, err
	}
	closePool := func() {
		if ph != nil {
			_ = ph.Close()
		}
		if mh != nil {
			_ = mh.Close()
		}
	}

	part := &queueGroupPartition{
		partID:            partID,
		group:             g,
		pebbleHandle:      ph,
		memHandle:         mh,
		coldIndex:         coldIdx,
		localEpoch:        epoch,
		active:            active,
		cpActivatedEpoch:  g.cpActivatedEpochFor(partID),
		snapInstalled:     false,
		snapEpoch:         epoch,
		snapSeq:           snapSeq,
		stagingTargetGen:  stagingTargetGen,
		snapDigest:        snapDigest,
		coldLogDigest:     coldLogDigest,
		committedSeq:      0,
		appliedPartSeq:    snapSeq,
		lastStagedPartSeq: snapSeq,
	}
	if err := g.buildPartitionEngines(ctx, partID, epoch, ph, mh, coldIdx, outboxRdr, part); err != nil {
		closePool()
		return nil, err
	}
	if part.ckptPartSeq < snapSeq {
		part.ckptPartSeq = snapSeq
	}

	g.mu.Lock()
	old := g.partitions[partID]
	g.partitions[partID] = part
	g.refreshPriorityPartsLocked()
	g.mu.Unlock()

	if old != nil {
		old.closeHandles()
	}
	part.qv2.SetRole(g.Role())
	return part, nil
}

func (g *QueueGroup) reopenAllPartitionsFromDB(
	ctx context.Context,
	snapRecords map[partition.PartitionID]qGroupSnapPartRecord,
	groupLSN uint64,
) (uint64, error) {
	var (
		entries []pebblepool.PartitionEntry
		err     error
	)
	if g.pebbleDB != nil {
		entries, err = g.pebbleDB.ListAllPartitions(g.groupID)
	} else if g.memDB != nil {
		entries, err = g.memDB.ListAllPartitions(g.groupID)
	} else {
		return 0, engine.ErrEngineClosed
	}
	if err != nil {
		return 0, err
	}

	// Close any existing open partitions first so OSFileStore directory LOCKs
	// are released cleanly before reopening coldlog stores.
	g.closeAllPartitions()

	nextParts := make(map[partition.PartitionID]*queueGroupPartition, len(entries))
	cleanupNext := func() {
		for _, p := range nextParts {
			p.closeHandles()
		}
	}

	effectiveGroupLSN := groupLSN
	for _, ent := range entries {
		if ent.Meta.ReclaimedBelowEpoch > 0 {
			g.recordReclaimedBelow(ent.PartitionID, partition.OwnershipEpoch(ent.Meta.ReclaimedBelowEpoch))
		}
		if ent.Meta.State == pebblepool.StateDeleted {
			continue
		}
		effEpoch := partition.OwnershipEpoch(ent.Meta.OwnershipEpoch)
		if !effEpoch.Valid() {
			effEpoch = 1
		}
		ph, mh, coldIdx, outboxRdr, err := g.openPoolHandle(ctx, ent.PartitionID, effEpoch, false)
		if err != nil {
			cleanupNext()
			return 0, err
		}
		frozen := ent.Meta.State == pebblepool.StateFrozen
		active := ent.Meta.State == pebblepool.StateActive || frozen
		var (
			snapInstalled    bool
			snapEpoch        partition.OwnershipEpoch
			snapSeq          partition.PartitionSeq
			stagingTargetGen = ent.Meta.StagingTargetGen
			snapDigest       = ent.Meta.SnapDigest
		)
		if sr, ok := snapRecords[ent.PartitionID]; ok {
			active = sr.Meta.State == pebblepool.StateActive || sr.Meta.State == pebblepool.StateFrozen
			snapInstalled = sr.SnapInstalled
			snapEpoch = sr.SnapEpoch
			snapSeq = sr.SnapSeq
			if sr.Meta.StagingTargetGen > stagingTargetGen {
				stagingTargetGen = sr.Meta.StagingTargetGen
			}
			if sr.Meta.SnapDigest != 0 {
				snapDigest = sr.Meta.SnapDigest
			}
		} else if ent.Meta.State == pebblepool.StateStaging && ent.Meta.AppliedGroupLSN > 0 {
			snapInstalled = true
			snapEpoch = effEpoch
			snapSeq = partition.PartitionSeq(ent.Meta.AppliedPartitionSeq)
		}
		if stagingTargetGen > 0 {
			g.advanceStagingGen(ent.PartitionID, nil, stagingTargetGen, false)
		}

		part := &queueGroupPartition{
			partID:              ent.PartitionID,
			group:               g,
			pebbleHandle:        ph,
			memHandle:           mh,
			coldIndex:           coldIdx,
			localEpoch:          effEpoch,
			active:              active,
			cpActivatedEpoch:    g.cpActivatedEpochFor(ent.PartitionID),
			frozen:              frozen,
			freezeFencing:       frozen,
			frozenEpoch:         partition.OwnershipEpoch(ent.Meta.FrozenEpoch),
			frozenAtSeq:         partition.PartitionSeq(ent.Meta.FrozenAtSeq),
			snapInstalled:       snapInstalled,
			snapEpoch:           snapEpoch,
			snapSeq:             snapSeq,
			stagingTargetGen:    stagingTargetGen,
			snapDigest:          snapDigest,
			lastAppliedGroupLSN: ent.Meta.AppliedGroupLSN,
		}
		if err := g.buildPartitionEngines(ctx, ent.PartitionID, effEpoch, ph, mh, coldIdx, outboxRdr, part); err != nil {
			if ph != nil {
				_ = ph.Close()
			}
			if mh != nil {
				_ = mh.Close()
			}
			cleanupNext()
			return 0, err
		}
		if part.coldLogDigest == 0 {
			part.coldLogDigest = computeColdLogSegmentsDigest(part.coldLog.ListSegments())
		}

		// Determine durable covered sequence: if queue_v2_checkpoint.bin +
		// qgroup_ckpt.bin do not cover ent.Meta.AppliedPartitionSeq (e.g., crash
		// before Checkpoint), clamp effectiveGroupLSN down so WAL replays all
		// un-checkpointed hot records into queueengine.Partition.
		durCkptSeq := part.durableCheckpointSeq()
		metaSeq := partition.PartitionSeq(ent.Meta.AppliedPartitionSeq)
		if durCkptSeq < metaSeq {
			part.recovering = true
			if part.ckptGroupLSN < effectiveGroupLSN {
				effectiveGroupLSN = part.ckptGroupLSN
			}
			part.appliedPartSeq = durCkptSeq
			part.lastStagedPartSeq = durCkptSeq
			if active || snapInstalled {
				part.committedSeq = durCkptSeq
			}
		} else {
			part.appliedPartSeq = metaSeq
			part.lastStagedPartSeq = metaSeq
			if active || snapInstalled {
				part.committedSeq = metaSeq
			}
			if ent.Meta.AppliedGroupLSN > part.ckptGroupLSN {
				part.ckptGroupLSN = ent.Meta.AppliedGroupLSN
			}
		}
		if len(entries) == 1 && ent.Meta.AppliedGroupLSN > groupLSN && durCkptSeq >= metaSeq {
			if ent.Meta.AppliedGroupLSN > effectiveGroupLSN && effectiveGroupLSN == groupLSN {
				effectiveGroupLSN = ent.Meta.AppliedGroupLSN
			}
		}

		nextParts[ent.PartitionID] = part
	}

	// recovery sets the WAL floor from wal.ckpt.  without an entry there it uses
	// effectiveGroupLSN+1.  a checkpoint of another shard can save that floor, so
	// each qgroup_ckpt.bin must reach it first.  pebble / memDB must be durable
	// too, because a remount in the same process can read writes that are not
	// flushed yet.
	floorLSN := effectiveGroupLSN
	if g.wal != nil {
		if r := g.wal.Checkpoint(g.groupID); r > 0 {
			floorLSN = min(floorLSN, r-1)
		} else if g.pebbleDB != nil {
			if err := g.pebbleDB.FlushContext(ctx); err != nil {
				cleanupNext()
				return 0, err
			}
		} else if g.memDB != nil {
			if effectiveGroupLSN > groupLSN {
				if err := g.memDB.SetGroupAppliedLSN(g.groupID, effectiveGroupLSN); err != nil {
					cleanupNext()
					return 0, err
				}
			}
			if err := g.memDB.FlushContext(ctx); err != nil {
				cleanupNext()
				return 0, err
			}
			if g.metaFS != nil && effectiveGroupLSN > 0 {
				if err := g.persistMemGroupSnap(ctx, effectiveGroupLSN); err != nil {
					cleanupNext()
					return 0, err
				}
			}
		}
	}
	if err := raiseCkptMeta(slices.Collect(maps.Values(nextParts)), floorLSN); err != nil {
		cleanupNext()
		return 0, err
	}

	g.mu.Lock()
	g.partitions = nextParts
	g.refreshPriorityPartsLocked()
	g.mu.Unlock()
	func() {
		g.readyPublishMu.Lock()
		defer g.readyPublishMu.Unlock()
		g.clearReadyHubLocked()
	}()

	// Sweep any orphaned part-* / part-*.stage-* / part-*.old-* directories on
	// disk under ColdLogDir left by a crashed/aborted install or reclaim whose
	// partition is not present in nextParts.
	if g.cfg.ColdLogDir != "" && g.cfg.ColdLogFSFactory == nil {
		if dirEntries, rerr := os.ReadDir(g.cfg.ColdLogDir); rerr == nil {
			liveDirs := make(map[string]struct{}, len(nextParts))
			for pid := range nextParts {
				liveDirs[fmt.Sprintf("part-%d", pid)] = struct{}{}
			}
			for _, de := range dirEntries {
				name := de.Name()
				if !strings.HasPrefix(name, "part-") {
					continue
				}
				if _, ok := liveDirs[name]; !ok {
					_ = os.RemoveAll(filepath.Join(g.cfg.ColdLogDir, name))
				}
			}
		}
	}

	for _, p := range nextParts {
		p.qv2.SetRole(g.Role())
	}

	g.applyQMu.Lock()
	g.applyQueue = nil
	g.applyQueueBytes = 0
	clear(g.pendingApplyByPart)
	g.lastStagedLSN = effectiveGroupLSN
	g.applyQMu.Unlock()

	g.appliedGroupLSN.Store(effectiveGroupLSN)
	return effectiveGroupLSN, nil
}

func (g *QueueGroup) closeAllPartitions() {
	g.mu.Lock()
	old := g.partitions
	g.partitions = make(map[partition.PartitionID]*queueGroupPartition)
	g.priorityParts.Store(nil)
	g.mu.Unlock()
	for _, p := range old {
		p.closeHandles()
	}
}

func (g *QueueGroup) closeAllPartSnapReads() {
	g.partMigMu.Lock()
	reads := g.partSnapReads
	g.partSnapReads = nil
	g.partMigMu.Unlock()
	for _, s := range reads {
		s.closeLocked()
	}
}

func (g *QueueGroup) closeAllMigrationSessions() {
	g.partMigMu.Lock()
	reads := g.partSnapReads
	installs := g.partSnapInstalls
	g.partSnapReads = nil
	g.partSnapInstalls = nil
	g.partSnapCompleted = nil
	g.partStagingGen = nil
	idle := make([]*qPartSnapInstallBuffer, 0, len(installs))
	for _, b := range installs {
		// the installer of a buffer in use still writes to it and aborts it.
		if !b.inUse {
			idle = append(idle, b)
		}
	}
	g.partMigMu.Unlock()
	for _, s := range reads {
		s.closeLocked()
	}
	abortQPartSnapInstallBuffers(idle)
}

func (g *QueueGroup) hideAndResetGroupInDB(ctx context.Context) error {
	g.closeAllMigrationSessions()

	// Collect partition IDs before closing so we can wipe their coldlog dirs.
	partIDs := make(map[partition.PartitionID]struct{})
	for _, p := range g.sortedPartitionsSnapshot() {
		partIDs[p.partID] = struct{}{}
	}
	g.mu.RLock()
	for pid := range g.knownColdLogParts {
		partIDs[pid] = struct{}{}
	}
	g.mu.RUnlock()
	g.closeAllPartitions()

	if g.pebbleDB != nil {
		entries, err := g.pebbleDB.ListPartitions(g.groupID)
		if err != nil {
			return err
		}
		for _, ent := range entries {
			partIDs[ent.PartitionID] = struct{}{}
			h, err := g.pebbleDB.OpenPartition(g.groupID, ent.PartitionID)
			if errors.Is(err, pebblepool.ErrPartitionNotFound) {
				continue
			}
			if err != nil {
				return err
			}
			hideErr := h.HideAndScheduleReclaim(ctx)
			_ = h.Close()
			if hideErr != nil && !errors.Is(hideErr, pebblepool.ErrPartitionDeleted) {
				return hideErr
			}
		}
		if err := g.pebbleDB.ClearGroupTombstones(ctx, g.groupID); err != nil {
			return err
		}
		if err := g.pebbleDB.SetGroupAppliedLSN(g.groupID, 0); err != nil {
			return err
		}
		if err := g.pebbleDB.FlushContext(ctx); err != nil {
			return err
		}
	} else if g.memDB != nil {
		entries, err := g.memDB.ListPartitions(g.groupID)
		if err != nil {
			return err
		}
		for _, ent := range entries {
			partIDs[ent.PartitionID] = struct{}{}
			h, err := g.memDB.OpenPartition(g.groupID, ent.PartitionID)
			if errors.Is(err, pebblepool.ErrPartitionNotFound) {
				continue
			}
			if err != nil {
				return err
			}
			hideErr := h.HideAndScheduleReclaim(ctx)
			_ = h.Close()
			if hideErr != nil && !errors.Is(hideErr, pebblepool.ErrPartitionDeleted) {
				return hideErr
			}
		}
		if err := g.memDB.ClearGroupTombstones(ctx, g.groupID); err != nil {
			return err
		}
		if err := g.memDB.SetGroupAppliedLSN(g.groupID, 0); err != nil {
			return err
		}
		if err := g.memDB.FlushContext(ctx); err != nil {
			return err
		}
		if err := g.removeMemGroupSnap(); err != nil {
			return err
		}
	}

	for pid := range partIDs {
		_ = g.removePartColdLogDir(pid)
	}
	// Also sweep any orphaned part-* / stage directories on disk under ColdLogDir
	// left by a prior crashed catchup or live partition snapshot install.
	if g.cfg.ColdLogDir != "" {
		if entries, rerr := os.ReadDir(g.cfg.ColdLogDir); rerr == nil {
			for _, de := range entries {
				if strings.HasPrefix(de.Name(), "part-") {
					_ = os.RemoveAll(filepath.Join(g.cfg.ColdLogDir, de.Name()))
				}
			}
		}
	}

	g.resetGroupMemory()
	return nil
}

func (g *QueueGroup) resetGroupMemory() {
	g.mu.Lock()
	clear(g.reclaimedBelow)
	clear(g.cpActivatedEpochs)
	clear(g.cpKnownEpochs)
	clear(g.knownColdLogParts)
	g.mu.Unlock()
	func() {
		g.readyPublishMu.Lock()
		defer g.readyPublishMu.Unlock()
		g.clearReadyHubLocked()
	}()

	g.applyQMu.Lock()
	g.applyQueue = nil
	g.applyQueueBytes = 0
	clear(g.pendingApplyByPart)
	g.lastStagedLSN = 0
	g.applyQMu.Unlock()
	g.appliedGroupLSN.Store(0)
	g.committedLSN.Store(0)
}

func (g *QueueGroup) setDBGroupAppliedLSN(lsn uint64) error {
	if g.pebbleDB != nil {
		return g.pebbleDB.SetGroupAppliedLSN(g.groupID, lsn)
	}
	if g.memDB != nil {
		return g.memDB.SetGroupAppliedLSN(g.groupID, lsn)
	}
	return engine.ErrEngineClosed
}

func (g *QueueGroup) flushDBContext(ctx context.Context) (uint64, error) {
	if ctx == nil {
		ctx = context.Background()
	}
	lsn := g.appliedGroupLSN.Load()
	if g.pebbleDB != nil {
		if err := g.pebbleDB.FlushContext(ctx); err != nil {
			return 0, err
		}
		g.clearUnflushedControlThrough(lsn)
		return lsn, nil
	}
	if g.memDB != nil {
		if err := g.memDB.FlushContext(ctx); err != nil {
			return 0, err
		}
		if err := g.persistMemGroupSnap(ctx, lsn); err != nil {
			return 0, err
		}
		g.clearUnflushedControlThrough(lsn)
		return lsn, nil
	}
	return 0, engine.ErrEngineClosed
}

func (g *QueueGroup) notifyApplied() {
	g.applyNotifyMu.Lock()
	if g.applyNotifyCh != nil {
		close(g.applyNotifyCh)
		g.applyNotifyCh = nil
	}
	g.applyNotifyMu.Unlock()
}

func (g *QueueGroup) appliedWaitChan() <-chan struct{} {
	g.applyNotifyMu.Lock()
	ch := g.applyNotifyCh
	if ch == nil {
		ch = make(chan struct{})
		g.applyNotifyCh = ch
	}
	g.applyNotifyMu.Unlock()
	return ch
}

func (g *QueueGroup) nonTransientApplyErr() error {
	g.statsMu.Lock()
	err := g.lastApplyErr
	g.statsMu.Unlock()
	if err == nil {
		return nil
	}
	if shard.Classify(err) == shard.ClassTransient {
		return nil
	}
	return err
}

func (g *QueueGroup) advanceAppliedGroupLSN(lsn uint64) {
	for {
		cur := g.appliedGroupLSN.Load()
		if lsn <= cur {
			return
		}
		if g.appliedGroupLSN.CompareAndSwap(cur, lsn) {
			g.notifyApplied()
			return
		}
	}
}

// stageWithApplyHook stages payload into shard.Runtime while keeping
// stagingInFlightLSN pinned from under the WAL lock until onStaged has
// registered the entry in applyQueue under RuntimeStage. This closes the
// window where a concurrent commit + applyUpTo could observe an empty
// applyQueue and advance appliedGroupLSN past an un-enqueued LSN.
// Caller must hold g.stageOrderMu.
func (g *QueueGroup) stageWithApplyHook(
	payload []byte,
	bypassAdmission bool,
	onStaged func(id shard.RecordID, resetGen uint64) error,
) (shard.Staged, error) {
	inflightSet := false
	defer func() {
		if inflightSet {
			g.stagingInFlightLSN.Store(0)
		}
	}()
	st, err := g.rt.StageWithLSNHook(
		payload,
		bypassAdmission,
		func(lsn uint64) {
			if lsn > 0 {
				g.stagingInFlightLSN.Store(lsn)
				inflightSet = true
			}
		},
		func(id shard.RecordID) error {
			hookErr := onStaged(id, g.rt.ResetGen())
			g.stagingInFlightLSN.Store(0)
			inflightSet = false
			return hookErr
		},
	)
	if err == nil && g.rt.CommittedLSN() >= st.ID.LSN {
		g.rt.WakeApplier()
	}
	return st, err
}

// bypassDiskFull reports whether env can be staged while the disk-full latch is
// set.  the WAL pending cap still applies, because the bypass skips that check
// too.  env is decoded only while the latch is set.
func (g *QueueGroup) bypassDiskFull(env partition.MutationEnvelope) bool {
	wc := g.walCoord
	if wc == nil || !wc.DiskFull() || wc.DiskNearlyExhausted() {
		return false
	}
	if limit := wc.MaxWALPendingBytes(); limit > 0 && wc.WALPendingBytes() >= limit {
		return false
	}
	return queueengine.IsDrainEnvelope(env)
}

func (g *QueueGroup) enqueueApplyEntry(ent queueGroupApplyEntry) {
	g.applyQMu.Lock()
	g.applyQueue = append(g.applyQueue, ent)
	g.applyQueueBytes += int64(ent.payloadBytes)
	if ent.partID.Valid() {
		if g.pendingApplyByPart == nil {
			g.pendingApplyByPart = make(map[partition.PartitionID]int)
		}
		g.pendingApplyByPart[ent.partID]++
	}
	if ent.lsn > g.lastStagedLSN {
		g.lastStagedLSN = ent.lsn
	}
	g.applyQMu.Unlock()
}

// needsFlushForPartition reports whether partID has any queued unapplied
// record or whether committed records exist beyond lastStagedLSN (e.g. right
// after failover before follower records have been drained).
func (g *QueueGroup) needsFlushForPartition(partID partition.PartitionID) bool {
	committed := g.rt.CommittedLSN()
	if g.rt.AppliedLSN() >= committed {
		return false
	}
	g.applyQMu.Lock()
	pending := g.pendingApplyByPart[partID] > 0 || committed > g.lastStagedLSN
	g.applyQMu.Unlock()
	return pending
}

func (g *QueueGroup) hasCommittedBeyondLastStaged(committed uint64) bool {
	g.applyQMu.Lock()
	beyond := committed > g.lastStagedLSN
	g.applyQMu.Unlock()
	return beyond
}

type qGroupPersistFlight struct {
	done chan struct{}
	err  error
}

// persistCommitCoalesced runs FlushWAL (when needed) and PersistCommit for at
// least minLSN (advancing through the latest CommittedLSN) under a single-flight
// leader per QueueGroup so concurrent waitApplied and FlushPendingUpToContext
// callers share one wal.ckpt fsync instead of serializing on wal.PersistCommittedLSN.
func (g *QueueGroup) persistCommitCoalesced(ctx context.Context, minLSN uint64) error {
	for {
		if g.rt.PersistedCommittedLSN() >= minLSN {
			return nil
		}
		if err := ctx.Err(); err != nil {
			return contextCauseOrErr(ctx)
		}

		g.persistCommitMu.Lock()
		if g.rt.PersistedCommittedLSN() >= minLSN {
			g.persistCommitMu.Unlock()
			return nil
		}
		flight := g.persistCommitFlight
		if flight != nil {
			g.persistCommitMu.Unlock()
			select {
			case <-flight.done:
				if flight.err != nil && g.rt.PersistedCommittedLSN() < minLSN {
					return flight.err
				}
				continue
			case <-ctx.Done():
				return contextCauseOrErr(ctx)
			}
		}
		flight = &qGroupPersistFlight{done: make(chan struct{})}
		g.persistCommitFlight = flight
		g.persistCommitMu.Unlock()

		var err error
		func() {
			defer func() {
				g.persistCommitMu.Lock()
				if g.persistCommitFlight == flight {
					g.persistCommitFlight = nil
				}
				g.persistCommitMu.Unlock()
				flight.err = err
				close(flight.done)
			}()

			target := max(minLSN, g.rt.CommittedLSN())
			if g.wal != nil && g.rt.DurableLSN() < target {
				if ferr := g.rt.FlushWAL(); ferr != nil {
					err = ferr
					return
				}
			}
			// Re-read CommittedLSN after FlushWAL so commits that arrived during
			// WAL flush are persisted in the same wal.ckpt sync.
			target = max(target, g.rt.CommittedLSN())
			err = g.rt.PersistCommit(target)
		}()

		return err
	}
}

func (g *QueueGroup) waitApplied(ctx context.Context, st shard.Staged) error {
	if ctx == nil {
		ctx = context.Background()
	}
	for g.appliedGroupLSN.Load() < st.ID.LSN {
		if g.rt.ResetGen() != st.ResetGen || g.rt.Fenced() || g.rt.Wiping() {
			return fmt.Errorf("%w: %w", engine.ErrMutationOutcomeUnknown, engine.ErrFenced)
		}
		if g.rt.Closed() {
			return fmt.Errorf("%w: %w", engine.ErrMutationOutcomeUnknown, engine.ErrEngineClosed)
		}
		if err := g.rt.UnhealthyError(); err != nil {
			return fmt.Errorf("%w: %w", engine.ErrMutationOutcomeUnknown, err)
		}
		if g.rt.Installing() || g.rt.NeedsCatchup() {
			return fmt.Errorf("%w: %w", engine.ErrMutationOutcomeUnknown, ErrNeedCatchup)
		}
		if err := ctx.Err(); err != nil {
			return fmt.Errorf("%w: %w", engine.ErrMutationOutcomeUnknown, contextCauseOrErr(ctx))
		}

		if g.rt.PersistedCommittedLSN() < st.ID.LSN {
			if err := g.persistCommitCoalesced(ctx, st.ID.LSN); err != nil {
				return fmt.Errorf("%w: %w", engine.ErrMutationOutcomeUnknown, mapQueueGroupErr(err))
			}
		}

		if !g.deferEngineApply {
			// ApplyModeManual has no background runApplier goroutine; step apply directly.
			if g.rt.PersistedCommittedLSN() >= st.ID.LSN {
				if _, _, err := g.rt.StepApplyUpToWithGen(ctx, st.ID.LSN, st.ResetGen); err != nil {
					return fmt.Errorf("%w: %w", engine.ErrMutationOutcomeUnknown, mapQueueGroupErr(err))
				}
			}
			if g.appliedGroupLSN.Load() >= st.ID.LSN {
				break
			}
			if g.rt.ResetGen() != st.ResetGen || g.rt.Fenced() || g.rt.Wiping() {
				return fmt.Errorf("%w: %w", engine.ErrMutationOutcomeUnknown, engine.ErrFenced)
			}
			if g.rt.Closed() {
				return fmt.Errorf("%w: %w", engine.ErrMutationOutcomeUnknown, engine.ErrEngineClosed)
			}
			if err := g.rt.UnhealthyError(); err != nil {
				return fmt.Errorf("%w: %w", engine.ErrMutationOutcomeUnknown, err)
			}
			if err := ctx.Err(); err != nil {
				return fmt.Errorf("%w: %w", engine.ErrMutationOutcomeUnknown, contextCauseOrErr(ctx))
			}
			tm := time.NewTimer(time.Millisecond)
			select {
			case <-tm.C:
			case <-ctx.Done():
				tm.Stop()
				return fmt.Errorf("%w: %w", engine.ErrMutationOutcomeUnknown, contextCauseOrErr(ctx))
			}
			continue
		}

		waitCh := g.appliedWaitChan()
		if g.appliedGroupLSN.Load() >= st.ID.LSN {
			break
		}
		if g.rt.ResetGen() != st.ResetGen || g.rt.Fenced() || g.rt.Wiping() {
			return fmt.Errorf("%w: %w", engine.ErrMutationOutcomeUnknown, engine.ErrFenced)
		}
		if g.rt.Closed() {
			return fmt.Errorf("%w: %w", engine.ErrMutationOutcomeUnknown, engine.ErrEngineClosed)
		}
		if err := g.rt.UnhealthyError(); err != nil {
			return fmt.Errorf("%w: %w", engine.ErrMutationOutcomeUnknown, err)
		}
		if err := g.nonTransientApplyErr(); err != nil && g.appliedGroupLSN.Load() < st.ID.LSN {
			return fmt.Errorf("%w: %w", engine.ErrMutationOutcomeUnknown, mapQueueGroupErr(err))
		}
		g.rt.WakeApplier()

		tm := time.NewTimer(5 * time.Millisecond)
		select {
		case <-waitCh:
			tm.Stop()
		case <-tm.C:
		case <-ctx.Done():
			tm.Stop()
			return fmt.Errorf("%w: %w", engine.ErrMutationOutcomeUnknown, contextCauseOrErr(ctx))
		}
	}
	return nil
}

// -----------------------------------------------------------------------------
// Primary Queue Operations (Epoch-Fenced, Replicated via shard.Runtime)
// -----------------------------------------------------------------------------

func (g *QueueGroup) stagePrimaryQueueEnvelope(
	ctx context.Context,
	part *queueGroupPartition,
	env partition.MutationEnvelope,
) (func(context.Context) error, bool, error) {
	preAbort := func(err error) (func(context.Context) error, bool, error) {
		return nil, true, queueengine.PreStageAbortError{Err: mapQueueGroupErr(err)}
	}
	if ctx == nil {
		ctx = context.Background()
	}
	if err := ctx.Err(); err != nil {
		return preAbort(contextCauseOrErr(ctx))
	}
	if g.rt.Closed() {
		return preAbort(engine.ErrEngineClosed)
	}
	if g.rt.Wiping() || g.rt.Fenced() {
		return preAbort(engine.ErrFenced)
	}
	if part.retired.Load() {
		return preAbort(engine.ErrFenced)
	}
	if err := g.rt.UnhealthyError(); err != nil {
		return preAbort(err)
	}

	raw, err := partition.EncodeEnvelope(env)
	if err != nil {
		return preAbort(err)
	}
	lastSeq, err := env.LastSeq()
	if err != nil {
		return preAbort(err)
	}
	bypassAdmission := g.bypassDiskFull(env)
	stagedItems := extractStagedPrimaryItems(env)

	var (
		st                 shard.Staged
		envCopy            partition.MutationEnvelope
		truncGen           uint64
		stagedRecordActive bool
	)
	err = g.rt.WithEngine(func(shard.Engine) error {
		defer func() {
			if stagedRecordActive {
				part.endStagedRecord(truncGen)
			}
		}()
		if part.retired.Load() {
			return engine.ErrFenced
		}
		orderWaitStart := time.Now()
		g.stageOrderMu.Lock()
		stageOrderHeld := true
		defer func() {
			if stageOrderHeld {
				g.stageOrderMu.Unlock()
			}
		}()
		walStageStart := time.Now()
		var stageErr error
		st, stageErr = g.stageWithApplyHook(raw, bypassAdmission, func(id shard.RecordID, _ uint64) error {
			envCopy = env
			envCopy.GroupLSN = partition.GroupLSN(id.LSN)
			if len(stagedItems) > 0 {
				truncGen = part.beginStagedRecord()
				stagedRecordActive = true
			}
			part.mu.Lock()
			if lastSeq > part.lastStagedPartSeq {
				part.lastStagedPartSeq = lastSeq
			}
			if lastSeq > part.qv2SeqFloor {
				part.qv2SeqFloor = lastSeq
			}
			part.mu.Unlock()

			g.enqueueApplyEntry(queueGroupApplyEntry{
				lsn:              id.LSN,
				partID:           part.partID,
				kind:             qApplyKindQueue,
				env:              envCopy,
				lastPartSeq:      lastSeq,
				payloadBytes:     int32(min(len(raw), math.MaxInt32)),
				fromPrimaryQueue: true,
			})
			return nil
		})
		stageOrderHeld = false
		g.stageOrderMu.Unlock()
		walStageEnd := time.Now()
		g.stageOrderMuWaitNS.Add(uint64(walStageStart.Sub(orderWaitStart)))
		g.stageWALNS.Add(uint64(walStageEnd.Sub(walStageStart)))
		if stageErr != nil {
			return stageErr
		}

		if stagedRecordActive {
			stagedRecordActive = false
			part.recordStagedPrimaryItems(stagedItems, st.ID.LSN, st.ResetGen, truncGen)
		}
		return nil
	})
	if err != nil {
		return preAbort(err)
	}

	finish := func(finishCtx context.Context) error {
		if finishCtx == nil {
			finishCtx = context.Background()
		}
		if err := g.rt.Finish(finishCtx, st); err != nil {
			return mapQueueGroupErr(err)
		}
		// Apply committed record and wait until applyUpTo has covered st.ID.LSN
		// (even if PauseAndDrainApply temporarily paused apply) so queueengine.Partition
		// never bypasses applyUpTo with a synthetic GroupLSN.
		return g.waitApplied(finishCtx, st)
	}
	return finish, true, nil
}

// ensureEngineEpochReady waits for deferred apply to propagate part.localEpoch
// into part.qv2 before primary writes or reads are admitted so committed
// ActivatePartition / UnfreezePartition epoch bumps never race with stale
// engine envelopes. Caller must not hold part.mu or part.inFlightWrites.
func (g *QueueGroup) ensureEngineEpochReady(ctx context.Context, part *queueGroupPartition) error {
	if part == nil {
		return ErrPartNotFound
	}
	if ctx == nil {
		ctx = context.Background()
	}
	for {
		if err := ctx.Err(); err != nil {
			return contextCauseOrErr(ctx)
		}
		part.mu.RLock()
		localEpoch := part.localEpoch
		ctrlLSN := part.epochControlLSN
		qv2 := part.qv2
		reclaimed := part.reclaimed || part.reclaimFencing
		frozen := part.frozen || part.freezeFencing
		part.mu.RUnlock()

		if qv2 == nil || qv2.OwnershipEpoch() >= localEpoch {
			return nil
		}
		if reclaimed {
			return ErrPartReclaimed
		}
		if frozen {
			return ErrPartFrozen
		}
		if part.retired.Load() || g.rt.Fenced() || g.rt.Wiping() {
			return engine.ErrFenced
		}
		if g.rt.Closed() {
			return engine.ErrEngineClosed
		}
		if g.Role() != queueengine.RolePrimary {
			return queueengine.ErrNotPrimary
		}
		committed := g.rt.CommittedLSN()
		targetLSN := ctrlLSN
		if targetLSN == 0 {
			targetLSN = committed
		}
		if targetLSN == 0 || committed == 0 {
			// Engine epoch lags localEpoch with no committed WAL record to apply;
			// fail closed instead of returning nil so callers never busy-loop.
			return ErrPartFutureEpoch
		}
		if err := g.FlushPendingUpToContext(ctx, targetLSN); err != nil {
			return err
		}
		if qv2.OwnershipEpoch() >= localEpoch {
			return nil
		}
		committedNow := g.rt.CommittedLSN()
		if committedNow > targetLSN {
			if err := g.FlushPendingUpToContext(ctx, committedNow); err != nil {
				return err
			}
			if qv2.OwnershipEpoch() >= localEpoch {
				return nil
			}
		}
		if g.appliedGroupLSN.Load() >= g.rt.CommittedLSN() {
			return ErrPartFutureEpoch
		}
	}
}

func (g *QueueGroup) preparePrimaryWrite(
	ctx context.Context,
	partID partition.PartitionID,
	epoch partition.OwnershipEpoch,
) (*queueGroupPartition, error) {
	if ctx == nil {
		ctx = context.Background()
	}
	for {
		if err := ctx.Err(); err != nil {
			return nil, contextCauseOrErr(ctx)
		}
		if g.rt.Closed() {
			return nil, engine.ErrEngineClosed
		}
		if g.rt.Fenced() || g.rt.Wiping() {
			return nil, engine.ErrFenced
		}
		if g.Role() != queueengine.RolePrimary {
			return nil, queueengine.ErrNotPrimary
		}
		if err := g.rt.UnhealthyError(); err != nil {
			return nil, err
		}
		part := g.partition(partID)
		if part == nil {
			if epoch.Valid() && epoch < g.reclaimedBelowFor(partID) {
				return nil, ErrPartReclaimed
			}
			return nil, ErrPartNotFound
		}
		if err := g.ensureEngineEpochReady(ctx, part); err != nil {
			return nil, err
		}
		if err := part.beginWrite(epoch); err != nil {
			return nil, err
		}
		part.mu.RLock()
		engineBehind := part.qv2 != nil && part.qv2.OwnershipEpoch() < part.localEpoch
		part.mu.RUnlock()
		if engineBehind {
			part.endWrite()
			continue
		}
		if part.coldLog != nil {
			if herr := part.coldLog.HaltedErr(); herr != nil {
				part.endWrite()
				return nil, g.observeColdErr(herr)
			}
		}
		return part, nil
	}
}

func (g *QueueGroup) preparePrimaryRead(
	ctx context.Context,
	partID partition.PartitionID,
	epoch partition.OwnershipEpoch,
) (*queueGroupPartition, qPartReadToken, error) {
	if ctx == nil {
		ctx = context.Background()
	}
	for {
		if err := ctx.Err(); err != nil {
			return nil, qPartReadToken{}, contextCauseOrErr(ctx)
		}
		if g.rt.Closed() {
			return nil, qPartReadToken{}, engine.ErrEngineClosed
		}
		if g.rt.Fenced() || g.rt.Wiping() {
			return nil, qPartReadToken{}, engine.ErrFenced
		}
		if g.Role() != queueengine.RolePrimary {
			return nil, qPartReadToken{}, queueengine.ErrNotPrimary
		}
		if err := g.rt.UnhealthyError(); err != nil {
			return nil, qPartReadToken{}, err
		}
		if part := g.partition(partID); part != nil {
			if err := g.ensureEngineEpochReady(ctx, part); err != nil {
				return nil, qPartReadToken{}, err
			}
		}
		part, tok, err := g.partitionForAccessContext(ctx, partID, epoch, false)
		if err != nil {
			return nil, qPartReadToken{}, err
		}
		if part != nil && part.qv2 != nil && part.qv2.OwnershipEpoch() < tok.epoch {
			continue
		}
		if part != nil && part.coldLog != nil {
			if herr := part.coldLog.HaltedErr(); herr != nil {
				return nil, qPartReadToken{}, g.observeColdErr(herr)
			}
		}
		return part, tok, nil
	}
}

// flushPartitionIfNeeded drains deferred applies for part when DeferEngineApply
// is active and committed records for part are still pending apply.
func (g *QueueGroup) flushPartitionIfNeeded(ctx context.Context, part *queueGroupPartition) error {
	if g.deferEngineApply && g.needsFlushForPartition(part.partID) {
		return g.FlushPendingReplicatedContext(ctx)
	}
	return nil
}

func (g *QueueGroup) stageDeferredQueueOps(
	ctx context.Context,
	part *queueGroupPartition,
	epoch partition.OwnershipEpoch,
	ops []queueengine.WALOp,
	prevalidateReqs []stqueue.EnqueueReq,
	itemKeys []stqueue.ItemKey,
) (partition.PartitionSeq, queueengine.EnqueueResp, error) {
	// Only the 8-byte FirstSeq field in the envelope header depends on the next
	// partition sequence. Pre-encode both the batch payload and the full
	// envelope with a placeholder FirstSeq before taking part.stageMu so
	// allocation and payload copying happen off-lock; under part.stageMu we
	// patch raw[17:25] in place before handing raw to WAL/replication.
	if part.qv2 == nil {
		return 0, queueengine.EnqueueResp{}, engine.ErrEngineClosed
	}
	payload, err := queueengine.EncodeBatchOps(ops)
	if err != nil {
		return 0, queueengine.EnqueueResp{}, err
	}
	env := partition.MutationEnvelope{
		PartitionID:    part.partID,
		OwnershipEpoch: epoch,
		FirstSeq:       1, // placeholder; patched under part.stageMu before staging
		BatchCount:     uint32(len(ops)),
		Payload:        payload,
	}
	raw, err := partition.EncodeEnvelope(env)
	if err != nil {
		return 0, queueengine.EnqueueResp{}, err
	}

	g.stageOpsCount.Add(1)
	stageWaitStart := time.Now()
	part.stageMu.Lock()
	stageHoldStart := time.Now()
	var (
		stageWaitNS = uint64(stageHoldStart.Sub(stageWaitStart))
		prevalNS    uint64
		orderWaitNS uint64
		walStageNS  uint64
		stageHeld   = true
	)
	releaseStage := func() {
		if stageHeld {
			stageHeld = false
			part.stageMu.Unlock()
			holdDur := uint64(time.Since(stageHoldStart))
			if stageWaitNS > 0 {
				g.stageMuWaitNS.Add(stageWaitNS)
				stageWaitNS = 0
			}
			g.stageMuHoldNS.Add(holdDur)
			if prevalNS > 0 {
				g.prevalidateNS.Add(prevalNS)
				prevalNS = 0
			}
			if orderWaitNS > 0 {
				g.stageOrderMuWaitNS.Add(orderWaitNS)
				orderWaitNS = 0
			}
			if walStageNS > 0 {
				g.stageWALNS.Add(walStageNS)
				walStageNS = 0
			}
		}
	}
	defer releaseStage()

	for {
		waitEnt, needWait := part.lookupAnyStagedItemKey(itemKeys)
		if needWait {
			// Wait for the conflicting staged record to quorum-commit before
			// reporting ErrDuplicateItem so an uncommitted/truncated record never
			// causes a false duplicate rejection.
			releaseStage()
			if werr := g.rt.WaitCommittedSinceReset(ctx, waitEnt.lsn, waitEnt.resetGen); werr != nil {
				return 0, queueengine.EnqueueResp{}, mapQueueGroupErr(werr)
			}
			if waitEnt.mustWaitApply {
				if ferr := g.FlushPendingUpToContext(ctx, waitEnt.lsn); ferr != nil {
					return 0, queueengine.EnqueueResp{}, ferr
				}
			}
			stageWaitStart = time.Now()
			part.stageMu.Lock()
			stageHoldStart = time.Now()
			stageWaitNS = uint64(stageHoldStart.Sub(stageWaitStart))
			stageHeld = true
			if waitEnt.mustWaitApply {
				// Applied state is now authoritative for waitEnt.lsn (which may
				// have failed logically, e.g. stale CommitLease or singleton
				// conflict). Re-check stagedItemKeys and run PrevalidateEnqueue
				// against applied state rather than returning a false duplicate.
				continue
			}
			// Re-check: if still staged (now committed!) or now applied, reject.
			if dupKey, dupGroupID, stillDup := part.findMatchingStagedItemKey(itemKeys, waitEnt.lsn, waitEnt.resetGen); stillDup {
				return 0, queueengine.EnqueueResp{ItemKey: dupKey, ExistingGroupID: dupGroupID}, stqueue.ErrDuplicateItem
			}
			continue
		}
		break
	}
	if len(prevalidateReqs) > 0 {
		prevalStart := stageHoldStart
		for _, req := range prevalidateReqs {
			if rejectResp, err := part.qv2.PrevalidateEnqueue(ctx, req); err != nil {
				prevalNS += uint64(time.Since(prevalStart))
				return 0, rejectResp, err
			}
		}
		prevalNS += uint64(time.Since(prevalStart))
	}

	part.mu.RLock()
	firstSeq := part.lastStagedPartSeq + 1
	part.mu.RUnlock()

	if err := partition.PatchEnvelopeFirstSeq(raw, firstSeq); err != nil {
		return 0, queueengine.EnqueueResp{}, err
	}
	env.FirstSeq = firstSeq
	if err := g.checkOverlayBudget(int64(len(raw))); err != nil {
		return 0, queueengine.EnqueueResp{}, err
	}
	lastSeq, err := env.LastSeq()
	if err != nil {
		return 0, queueengine.EnqueueResp{}, err
	}

	var (
		st                 shard.Staged
		truncGen           uint64
		stagedRecordActive bool
	)
	err = g.rt.WithEngine(func(shard.Engine) error {
		defer func() {
			if stagedRecordActive {
				part.endStagedRecord(truncGen)
			}
		}()
		if part.retired.Load() {
			return engine.ErrFenced
		}
		orderWaitStart := time.Now()
		g.stageOrderMu.Lock()
		stageOrderHeld := true
		defer func() {
			if stageOrderHeld {
				g.stageOrderMu.Unlock()
			}
		}()
		walStageStart := time.Now()
		var stageErr error
		st, stageErr = g.stageWithApplyHook(raw, false, func(id shard.RecordID, _ uint64) error {
			envCopy := env
			envCopy.GroupLSN = partition.GroupLSN(id.LSN)
			truncGen = part.beginStagedRecord()
			stagedRecordActive = true
			part.mu.Lock()
			if lastSeq > part.lastStagedPartSeq {
				part.lastStagedPartSeq = lastSeq
			}
			part.mu.Unlock()

			g.enqueueApplyEntry(queueGroupApplyEntry{
				lsn:              id.LSN,
				partID:           part.partID,
				kind:             qApplyKindQueue,
				env:              envCopy,
				lastPartSeq:      lastSeq,
				payloadBytes:     int32(min(len(raw), math.MaxInt32)),
				fromPrimaryQueue: false,
			})
			return nil
		})
		stageOrderHeld = false
		g.stageOrderMu.Unlock()
		walStageEnd := time.Now()
		orderWaitNS += uint64(walStageStart.Sub(orderWaitStart))
		walStageNS += uint64(walStageEnd.Sub(walStageStart))
		if stageErr != nil {
			return stageErr
		}

		stagedRecordActive = false
		part.recordStagedEnqueueOps(ops, st.ID.LSN, st.ResetGen, truncGen)
		return nil
	})
	releaseStage()
	if err != nil {
		return 0, queueengine.EnqueueResp{}, mapQueueGroupErr(err)
	}
	if err := g.rt.Finish(ctx, st); err != nil {
		return 0, queueengine.EnqueueResp{}, mapQueueGroupErr(err)
	}
	if !g.deferEngineApply {
		if err := g.waitApplied(ctx, st); err != nil {
			return 0, queueengine.EnqueueResp{}, err
		}
	} else if g.Role() == queueengine.RolePrimary {
		// wake a worker so it can flush the committed WAL records.  apply
		// must also signal readiness because no worker may be waiting yet.
		if g.readyHub != nil {
			switch len(prevalidateReqs) {
			case 0:
				g.readyHub.WakeOne()
			case 1:
				g.readyHub.WakeOneForPointer(prevalidateReqs[0].Pointer)
			default:
				var ptrsBuf [16]stqueue.PointerKey
				ptrs := ptrsBuf[:0]
				if len(prevalidateReqs) > len(ptrsBuf) {
					ptrs = make([]stqueue.PointerKey, 0, len(prevalidateReqs))
				}
				for i := range prevalidateReqs {
					ptrs = append(ptrs, prevalidateReqs[i].Pointer)
				}
				g.readyHub.WakeOneForPointers(ptrs)
			}
		}
		part.signalWake()
	}
	return firstSeq, queueengine.EnqueueResp{}, nil
}

func validateGroupEnqueueReq(req *stqueue.EnqueueReq) (stqueue.ItemKey, error) {
	if len(req.ItemID) == 0 || len(req.ItemID) > stqueue.MaxItemIDBytes {
		return stqueue.ItemKey{}, stqueue.ErrInvalidArg
	}
	if stqueue.IsFinalizeItemID(req.ItemID) {
		return stqueue.ItemKey{}, stqueue.ErrInvalidArg
	}
	if stqueue.IsFinalizePointer(req.Pointer) {
		return stqueue.ItemKey{}, stqueue.ErrInvalidArg
	}
	if len(req.ConstraintKeys) > stqueue.MaxConstraintKeysBytes {
		return stqueue.ItemKey{}, stqueue.ErrInvalidArg
	}
	if len(req.Payload) > stqueue.MaxItemPayloadBytes {
		return stqueue.ItemKey{}, stqueue.ErrInvalidArg
	}
	if req.HasSingletonKey || req.FinalizeOnEmpty || (req.Flags&stqueue.ItemFlagFinalizeOnEmpty != 0) {
		if req.GroupID == ([16]byte{}) {
			return stqueue.ItemKey{}, stqueue.ErrInvalidArg
		}
	}
	if req.PriorityHint > 0 {
		lvl := req.PriorityScopeLevel
		if lvl == 0 {
			lvl = stqueue.ScopeLevelL4
		}
		if lvl != stqueue.ScopeLevelL4 && lvl != stqueue.ScopeLevelPointer {
			return stqueue.ItemKey{}, stqueue.ErrInvalidArg
		}
	}
	return stqueue.HashItemID(req.ItemID), nil
}

func buildQueueWALEnqueueOp(req stqueue.EnqueueReq, itemKey stqueue.ItemKey, nowMS int64) queueengine.WALOp {
	flags := req.Flags &^ stqueue.ItemFlagFinalize
	if req.FinalizeOnEmpty {
		flags |= stqueue.ItemFlagFinalizeOnEmpty
	}
	return queueengine.WALOp{
		Kind:               queueengine.OpEnqueue,
		NowMS:              nowMS,
		Pointer:            req.Pointer,
		ItemID:             slices.Clone(req.ItemID),
		ItemKey:            itemKey,
		GroupID:            req.GroupID,
		AtMS:               req.AtMS,
		Flags:              flags,
		Attempt:            req.Attempt,
		PointerFlags:       req.PointerFlags,
		Sequential:         req.Sequential || (req.PointerFlags&stqueue.PointerFlagSequential != 0),
		ConstraintKeys:     slices.Clone(req.ConstraintKeys),
		Payload:            slices.Clone(req.Payload),
		SingletonKeyHash:   req.SingletonKeyHash,
		HasSingletonKey:    req.HasSingletonKey,
		TrackSingleton:     req.TrackSingleton,
		FinalizeOnEmpty:    req.FinalizeOnEmpty || (flags&stqueue.ItemFlagFinalizeOnEmpty != 0),
		PriorityHint:       req.PriorityHint,
		PriorityVersion:    req.PriorityVersion,
		PriorityScopeLevel: req.PriorityScopeLevel,
	}
}

func (g *QueueGroup) preparePrimaryWriteWithPostCommit(
	ctx context.Context,
	partID partition.PartitionID,
	epoch partition.OwnershipEpoch,
) (*queueGroupPartition, context.Context, func(), error) {
	part, err := g.preparePrimaryWrite(ctx, partID, epoch)
	if err != nil {
		return nil, ctx, func() {}, err
	}
	pCtx, finish := engine.WithDeferredPostCommitWait(ctx)
	return part, pCtx, func() {
		part.endWrite()
		finish()
	}, nil
}

// effectiveNowMS returns the wall-clock timestamp clamped monotonically to at
// least part's highest applied WAL NowMS when available.
func (g *QueueGroup) effectiveNowMS(part *queueGroupPartition) int64 {
	if part != nil && part.qv2 != nil {
		return part.qv2.ClampedNowMS()
	}
	return g.clock.NowMS()
}

// Enqueue appends one item to partID fenced by epoch. When DeferEngineApply is
// true, it stages and quorum-commits the WAL record without waiting for Apply.
func (g *QueueGroup) Enqueue(ctx context.Context, partID partition.PartitionID, epoch partition.OwnershipEpoch, req stqueue.EnqueueReq) (queueengine.EnqueueResp, error) {
	part, ctx, doneWrite, err := g.preparePrimaryWriteWithPostCommit(ctx, partID, epoch)
	if err != nil {
		return queueengine.EnqueueResp{}, err
	}
	defer doneWrite()

	hasSketchSample := req.RawKeyHash != 0 || len(req.KeySample) > 0
	if !req.HasSingletonKey && !req.TrackSingleton && !hasSketchSample {
		itemKey, err := validateGroupEnqueueReq(&req)
		if err != nil {
			return queueengine.EnqueueResp{}, err
		}
		nowMS := g.effectiveNowMS(part)
		op := buildQueueWALEnqueueOp(req, itemKey, nowMS)
		seq, rejectResp, err := g.stageDeferredQueueOps(ctx, part, epoch, []queueengine.WALOp{op}, []stqueue.EnqueueReq{req}, []stqueue.ItemKey{itemKey})
		if err != nil {
			return rejectResp, err
		}
		return queueengine.EnqueueResp{
			Seq:        seq,
			ItemKey:    itemKey,
			DirectCold: g.isDirectColdEnqueue(req, nowMS),
		}, nil
	}

	if err := g.flushPartitionIfNeeded(ctx, part); err != nil {
		return queueengine.EnqueueResp{}, err
	}
	return part.qv2.Enqueue(ctx, req)
}

// EnqueueBatch appends multiple items atomically to partID fenced by epoch.
func (g *QueueGroup) EnqueueBatch(ctx context.Context, partID partition.PartitionID, epoch partition.OwnershipEpoch, reqs []stqueue.EnqueueReq) ([]queueengine.EnqueueResp, error) {
	part, ctx, doneWrite, err := g.preparePrimaryWriteWithPostCommit(ctx, partID, epoch)
	if err != nil {
		return nil, err
	}
	defer doneWrite()

	if len(reqs) == 0 {
		return nil, nil
	}
	needsPrimaryPath := false
	for i := range reqs {
		if reqs[i].HasSingletonKey || reqs[i].TrackSingleton || reqs[i].RawKeyHash != 0 || len(reqs[i].KeySample) > 0 {
			needsPrimaryPath = true
			break
		}
	}
	if !needsPrimaryPath {
		nowMS := g.effectiveNowMS(part)
		children := make([]queueengine.WALOp, len(reqs))
		resps := make([]queueengine.EnqueueResp, len(reqs))
		keys := make([]stqueue.ItemKey, len(reqs))
		seen := make(map[stqueue.ItemKey]struct{}, len(reqs))
		for i, r := range reqs {
			ik, err := validateGroupEnqueueReq(&r)
			if err != nil {
				return nil, err
			}
			if _, dup := seen[ik]; dup {
				return nil, stqueue.ErrDuplicateItem
			}
			seen[ik] = struct{}{}
			keys[i] = ik
			children[i] = buildQueueWALEnqueueOp(r, ik, nowMS)
			resps[i] = queueengine.EnqueueResp{
				ItemKey:    ik,
				DirectCold: g.isDirectColdEnqueue(r, nowMS),
			}
		}
		op := queueengine.WALOp{Kind: queueengine.OpEnqueueBatch, NowMS: nowMS, Items: children}
		seq, _, err := g.stageDeferredQueueOps(ctx, part, epoch, []queueengine.WALOp{op}, reqs, keys)
		if err != nil {
			return nil, err
		}
		for i := range resps {
			resps[i].Seq = seq
		}
		return resps, nil
	}

	if err := g.flushPartitionIfNeeded(ctx, part); err != nil {
		return nil, err
	}
	return part.qv2.EnqueueBatch(ctx, reqs)
}

func (g *QueueGroup) isDirectColdEnqueue(req stqueue.EnqueueReq, nowMS int64) bool {
	leadMS := g.cfg.DirectColdLeadMS
	if leadMS <= 0 {
		leadMS = queueengine.DefaultDirectColdLeadMS
	}
	return req.AtMS > nowMS && uint64(req.AtMS)-uint64(nowMS) > uint64(leadMS)
}

// ClaimBatch leases up to req.MaxItems due items from partID fenced by epoch.
func (g *QueueGroup) ClaimBatch(ctx context.Context, partID partition.PartitionID, epoch partition.OwnershipEpoch, req queueengine.ClaimBatchReq) (queueengine.ClaimBatchResp, error) {
	part, ctx, doneWrite, err := g.preparePrimaryWriteWithPostCommit(ctx, partID, epoch)
	if err != nil {
		return queueengine.ClaimBatchResp{}, err
	}
	defer doneWrite()

	boundClaimResponse(&req)
	ctx = coldlog.WithRangeReadCounter(ctx, &g.claimReads)
	if !req.Provisional {
		if g.deferEngineApply {
			applied := g.appliedGroupLSN.Load()
			committed := g.rt.CommittedLSN()
			if applied < committed {
				needLSN := min(part.pendingPointer(req.Pointer, applied).latest, committed)
				if g.hasCommittedBeyondLastStaged(committed) {
					needLSN = committed
				}
				if needLSN > applied {
					if ferr := g.FlushPendingUpToContext(ctx, needLSN); ferr != nil {
						return queueengine.ClaimBatchResp{}, ferr
					}
				}
			}
		}
		resp, err := part.qv2.ClaimBatch(ctx, req)
		if err != nil {
			return queueengine.ClaimBatchResp{}, g.observeColdErr(err)
		}
		return resp, nil
	}

	if g.deferEngineApply {
		applied := g.appliedGroupLSN.Load()
		committed := g.rt.CommittedLSN()
		if applied < committed {
			needLSN := min(part.pendingPointer(req.Pointer, applied).latest, committed)
			if g.readyHub == nil && g.hasCommittedBeyondLastStaged(committed) && g.needsFlushForPartition(part.partID) {
				needLSN = committed
			}
			if needLSN > applied {
				if ferr := g.FlushPendingUpToContext(ctx, needLSN); ferr != nil {
					return queueengine.ClaimBatchResp{}, ferr
				}
			}
		}
	}
	resp, err := part.qv2.ClaimBatch(ctx, req)
	if err != nil {
		return queueengine.ClaimBatchResp{}, g.observeColdErr(err)
	}
	if len(resp.Items) == 0 && !resp.Parked && !resp.RetrySelection && g.deferEngineApply {
		applied := g.appliedGroupLSN.Load()
		committed := g.rt.CommittedLSN()
		if applied < committed {
			needLSN := min(part.pendingPointer(req.Pointer, applied).latest, committed)
			if g.hasCommittedBeyondLastStaged(committed) && g.needsFlushForPartition(part.partID) {
				needLSN = committed
			}
			if needLSN > applied {
				if ferr := g.FlushPendingUpToContext(ctx, needLSN); ferr != nil {
					return queueengine.ClaimBatchResp{}, ferr
				}
				resp, err = part.qv2.ClaimBatch(ctx, req)
				if err != nil {
					return queueengine.ClaimBatchResp{}, g.observeColdErr(err)
				}
			}
		}
	}
	return resp, nil
}

// flushPendingForClaimRetry flushes deferred applies only when deferEngineApply
// is active and unapplied committed work exists for ptr (or partID), avoiding
// unnecessary full-group flushes on RetrySelection retries.
func (g *QueueGroup) flushPendingForClaimRetry(ctx context.Context, partID partition.PartitionID, ptr stqueue.PointerKey) error {
	if !g.deferEngineApply {
		return nil
	}
	applied := g.appliedGroupLSN.Load()
	committed := g.rt.CommittedLSN()
	if applied >= committed {
		return nil
	}
	var needLSN uint64
	if g.needsFlushForPartition(partID) {
		needLSN = committed
	} else if part := g.partition(partID); part != nil {
		needLSN = min(part.pendingPointer(ptr, applied).latest, committed)
	}
	if needLSN > applied {
		return g.FlushPendingUpToContext(ctx, needLSN)
	}
	return nil
}

// ConfirmLease promotes a provisional reservation into a replicated confirmed lease.
func (g *QueueGroup) ConfirmLease(ctx context.Context, partID partition.PartitionID, epoch partition.OwnershipEpoch, req queueengine.ConfirmLeaseReq) (queueengine.ConfirmLeaseResp, error) {
	part, ctx, doneWrite, err := g.preparePrimaryWriteWithPostCommit(ctx, partID, epoch)
	if err != nil {
		return queueengine.ConfirmLeaseResp{}, err
	}
	defer doneWrite()

	resp, err := part.qv2.ConfirmLease(ctx, req)
	if errors.Is(err, stqueue.ErrInvalidLease) && g.deferEngineApply && g.needsFlushForPartition(part.partID) {
		if ferr := g.FlushPendingReplicatedContext(ctx); ferr != nil {
			return queueengine.ConfirmLeaseResp{}, ferr
		}
		resp, err = part.qv2.ConfirmLease(ctx, req)
	}
	return resp, err
}

// ExtendLease extends an active replicated lease on partID.
func (g *QueueGroup) ExtendLease(ctx context.Context, partID partition.PartitionID, epoch partition.OwnershipEpoch, req queueengine.ExtendLeaseReq) error {
	part, ctx, doneWrite, err := g.preparePrimaryWriteWithPostCommit(ctx, partID, epoch)
	if err != nil {
		return err
	}
	defer doneWrite()

	err = part.qv2.ExtendLease(ctx, req)
	if errors.Is(err, stqueue.ErrInvalidLease) && g.deferEngineApply && g.needsFlushForPartition(part.partID) {
		if ferr := g.FlushPendingReplicatedContext(ctx); ferr != nil {
			return ferr
		}
		err = part.qv2.ExtendLease(ctx, req)
	}
	return err
}

// Requeue returns an actively leased item back to the queue on partID.
func (g *QueueGroup) Requeue(ctx context.Context, partID partition.PartitionID, epoch partition.OwnershipEpoch, req queueengine.RequeueReq) error {
	part, ctx, doneWrite, err := g.preparePrimaryWriteWithPostCommit(ctx, partID, epoch)
	if err != nil {
		return err
	}
	defer doneWrite()

	err = part.qv2.Requeue(ctx, req)
	if errors.Is(err, stqueue.ErrInvalidLease) && g.deferEngineApply && g.needsFlushForPartition(part.partID) {
		if ferr := g.FlushPendingReplicatedContext(ctx); ferr != nil {
			return ferr
		}
		err = part.qv2.Requeue(ctx, req)
	}
	return err
}

// AckLease permanently completes and removes an actively leased item on partID.
func (g *QueueGroup) AckLease(ctx context.Context, partID partition.PartitionID, epoch partition.OwnershipEpoch, req queueengine.AckLeaseReq) error {
	part, ctx, doneWrite, err := g.preparePrimaryWriteWithPostCommit(ctx, partID, epoch)
	if err != nil {
		return err
	}
	defer doneWrite()

	err = part.qv2.AckLease(ctx, req)
	if errors.Is(err, stqueue.ErrInvalidLease) && g.deferEngineApply && g.needsFlushForPartition(part.partID) {
		if ferr := g.FlushPendingReplicatedContext(ctx); ferr != nil {
			return ferr
		}
		err = part.qv2.AckLease(ctx, req)
	}
	return err
}

// CommitLease atomically acknowledges req.Ack and enqueues req.Next on partID.
func (g *QueueGroup) CommitLease(ctx context.Context, partID partition.PartitionID, epoch partition.OwnershipEpoch, req queueengine.CommitLeaseReq) ([]queueengine.EnqueueResp, error) {
	part, ctx, doneWrite, err := g.preparePrimaryWriteWithPostCommit(ctx, partID, epoch)
	if err != nil {
		return nil, err
	}
	defer doneWrite()

	resps, err := part.qv2.CommitLease(ctx, req)
	if errors.Is(err, stqueue.ErrInvalidLease) && g.deferEngineApply && g.needsFlushForPartition(part.partID) {
		if ferr := g.FlushPendingReplicatedContext(ctx); ferr != nil {
			return nil, ferr
		}
		resps, err = part.qv2.CommitLease(ctx, req)
	}
	return resps, err
}

// CancelItem cancels a specific item on partID.
func (g *QueueGroup) CancelItem(ctx context.Context, partID partition.PartitionID, epoch partition.OwnershipEpoch, req stqueue.CancelItemReq) error {
	part, ctx, doneWrite, err := g.preparePrimaryWriteWithPostCommit(ctx, partID, epoch)
	if err != nil {
		return err
	}
	defer doneWrite()

	if err := g.flushPartitionIfNeeded(ctx, part); err != nil {
		return err
	}
	return part.qv2.CancelItem(ctx, req)
}

// CancelGroup cancels all live items belonging to req.GroupID on partID.
func (g *QueueGroup) CancelGroup(ctx context.Context, partID partition.PartitionID, epoch partition.OwnershipEpoch, req stqueue.CancelGroupReq) error {
	part, ctx, doneWrite, err := g.preparePrimaryWriteWithPostCommit(ctx, partID, epoch)
	if err != nil {
		return err
	}
	defer doneWrite()

	if err := g.flushPartitionIfNeeded(ctx, part); err != nil {
		return err
	}
	return part.qv2.CancelGroup(ctx, req)
}

// BulkCancel cancels items matching req on partID.
func (g *QueueGroup) BulkCancel(ctx context.Context, partID partition.PartitionID, epoch partition.OwnershipEpoch, req stqueue.BulkCancelReq) error {
	part, ctx, doneWrite, err := g.preparePrimaryWriteWithPostCommit(ctx, partID, epoch)
	if err != nil {
		return err
	}
	defer doneWrite()

	if err := g.flushPartitionIfNeeded(ctx, part); err != nil {
		return err
	}
	return part.qv2.BulkCancel(ctx, req)
}

// ParkBucket parks req.Pointer on partID.
func (g *QueueGroup) ParkBucket(ctx context.Context, partID partition.PartitionID, epoch partition.OwnershipEpoch, req stqueue.ParkBucketReq) error {
	part, ctx, doneWrite, err := g.preparePrimaryWriteWithPostCommit(ctx, partID, epoch)
	if err != nil {
		return err
	}
	defer doneWrite()

	if err := g.flushPartitionIfNeeded(ctx, part); err != nil {
		return err
	}
	return part.qv2.ParkBucket(ctx, req)
}

// WakeGroup unparks pointers matching req on partID.
func (g *QueueGroup) WakeGroup(ctx context.Context, partID partition.PartitionID, epoch partition.OwnershipEpoch, req stqueue.WakeGroupReq) error {
	part, ctx, doneWrite, err := g.preparePrimaryWriteWithPostCommit(ctx, partID, epoch)
	if err != nil {
		return err
	}
	defer doneWrite()

	if err := g.flushPartitionIfNeeded(ctx, part); err != nil {
		return err
	}
	return part.qv2.WakeGroup(ctx, req)
}

// Scavenge expires stale provisional reservations and confirmed leases on partID.
func (g *QueueGroup) Scavenge(ctx context.Context, partID partition.PartitionID, epoch partition.OwnershipEpoch, req stqueue.ScavengeReq) (stqueue.ScavengeResp, error) {
	part, err := g.preparePrimaryWrite(ctx, partID, epoch)
	if err != nil {
		return stqueue.ScavengeResp{}, err
	}
	var resp stqueue.ScavengeResp
	func() {
		defer part.endWrite()
		if ferr := g.flushPartitionIfNeeded(ctx, part); ferr != nil {
			err = ferr
			return
		}
		resp, err = part.qv2.Scavenge(ctx, req)
	}()
	if errors.Is(err, shard.ErrNeedsCatchup) {
		g.rt.LatchNeedsCatchup()
	}
	return resp, err
}

// UnparkExpired stages bounded conditional wakes for parked pointers on partID
// whose WakeAtMS <= nowMS (all expired pointers when maxPointers <= 0).
func (g *QueueGroup) UnparkExpired(ctx context.Context, partID partition.PartitionID, epoch partition.OwnershipEpoch, nowMS int64, maxPointers int) (int, bool, error) {
	part := g.partition(partID)
	if part != nil && !part.retired.Load() && part.qv2 != nil && !part.qv2.HasExpiredParks(nowMS) {
		if !g.deferEngineApply || !g.needsFlushForPartition(partID) {
			return 0, false, nil
		}
	}
	part, err := g.preparePrimaryWrite(ctx, partID, epoch)
	if err != nil {
		return 0, false, err
	}
	defer part.endWrite()

	if err := g.flushPartitionIfNeeded(ctx, part); err != nil {
		return 0, false, err
	}
	return part.qv2.UnparkExpiredLimit(ctx, nowMS, maxPointers)
}

// NextLeaderMaintStartIdx returns the next round-robin starting partition index
// for periodic leader maintenance across n partitions.
func (g *QueueGroup) NextLeaderMaintStartIdx(n int) int {
	if g == nil || n <= 1 {
		return 0
	}
	return int((g.leaderMaintCursor.Add(1) - 1) % uint64(n))
}

// RecordParkExpiryBudgetExhausted increments the shard-level counter tracking
// leader passes that exhausted the park-expiry budget with expired parks still
// remaining.
func (g *QueueGroup) RecordParkExpiryBudgetExhausted() {
	if g != nil {
		g.parkExpiryBudgetExhaustedTotal.Add(1)
	}
}

// RunPartitionLeaderMaint runs lease scavenging and deadline-driven park expiry
// for partID under a single shared primary write preparation, avoiding extra
// group-wide apply flushes when neither leases nor parks are expired.
func (g *QueueGroup) RunPartitionLeaderMaint(
	ctx context.Context,
	partID partition.PartitionID,
	epoch partition.OwnershipEpoch,
	nowMS int64,
	scavengeReq stqueue.ScavengeReq,
	unparkLimit int,
) (scavengeResp stqueue.ScavengeResp, unparkRes queueengine.UnparkExpiredResult, scavengeErr error, unparkErr error) {
	part := g.partition(partID)
	if part == nil || part.retired.Load() || part.qv2 == nil {
		return stqueue.ScavengeResp{}, queueengine.UnparkExpiredResult{}, nil, nil
	}
	needScavenge := part.qv2.HasExpiredLeases(nowMS)
	needUnpark := part.qv2.HasExpiredParks(nowMS)
	if !needScavenge && (!needUnpark || unparkLimit <= 0) {
		return stqueue.ScavengeResp{}, queueengine.UnparkExpiredResult{HasMore: needUnpark && unparkLimit <= 0}, nil, nil
	}

	part, err := g.preparePrimaryWrite(ctx, partID, epoch)
	if err != nil {
		if needScavenge {
			return stqueue.ScavengeResp{}, queueengine.UnparkExpiredResult{HasMore: needUnpark}, err, nil
		}
		return stqueue.ScavengeResp{}, queueengine.UnparkExpiredResult{HasMore: needUnpark}, nil, err
	}
	func() {
		defer part.endWrite()
		if ferr := g.flushPartitionIfNeeded(ctx, part); ferr != nil {
			if needScavenge {
				scavengeErr = ferr
			} else {
				unparkErr = ferr
			}
			unparkRes.HasMore = needUnpark
			return
		}
		if ctx.Err() == nil && part.qv2.HasExpiredLeases(nowMS) {
			scavengeResp, scavengeErr = part.qv2.Scavenge(ctx, scavengeReq)
		}
		if ctx.Err() == nil && part.qv2.HasExpiredParks(nowMS) {
			if unparkLimit > 0 {
				unparkRes, unparkErr = part.qv2.UnparkExpiredLimitStats(ctx, nowMS, unparkLimit)
			} else {
				unparkRes.HasMore = true
			}
		} else if part.qv2.HasExpiredParks(nowMS) {
			unparkRes.HasMore = true
		}
	}()
	if errors.Is(scavengeErr, shard.ErrNeedsCatchup) || errors.Is(unparkErr, shard.ErrNeedsCatchup) {
		g.rt.LatchNeedsCatchup()
	}
	return scavengeResp, unparkRes, scavengeErr, unparkErr
}

// EmitReplicaDigest stages one replicated OpReplicaDigest record on partID
// (primary-only) carrying the previously captured enumerable logical digest.
func (g *QueueGroup) EmitReplicaDigest(ctx context.Context, partID partition.PartitionID, epoch partition.OwnershipEpoch) error {
	part, err := g.preparePrimaryWrite(ctx, partID, epoch)
	if err != nil {
		return err
	}
	defer part.endWrite()

	if err := g.flushPartitionIfNeeded(ctx, part); err != nil {
		return err
	}
	return part.qv2.EmitReplicaDigest(ctx)
}

// SnapshotLogicalState captures a non-destructive, tier-independent canonical
// snapshot of partID's complete logical state on this replica (primary or
// follower) for cross-replica parity verification.
func (g *QueueGroup) SnapshotLogicalState(ctx context.Context, partID partition.PartitionID, opts queueengine.LogicalSnapshotOpts) (queueengine.LogicalStateSnapshot, error) {
	if g == nil || g.rt == nil || g.rt.Closed() {
		return queueengine.LogicalStateSnapshot{}, engine.ErrEngineClosed
	}
	part := g.partition(partID)
	if part == nil || part.retired.Load() || part.qv2 == nil {
		return queueengine.LogicalStateSnapshot{}, ErrPartNotFound
	}
	if err := g.flushPartitionIfNeeded(ctx, part); err != nil {
		return queueengine.LogicalStateSnapshot{}, err
	}
	var snap queueengine.LogicalStateSnapshot
	err := g.rt.WithEngine(func(_ shard.Engine) error {
		g.snapImportMu.RLock()
		defer g.snapImportMu.RUnlock()
		part := g.partition(partID)
		if part == nil || part.retired.Load() || part.qv2 == nil {
			return ErrPartNotFound
		}
		var serr error
		snap, serr = part.qv2.SnapshotLogicalState(ctx, opts)
		return serr
	})
	if err != nil {
		return queueengine.LogicalStateSnapshot{}, mapQueueGroupErr(err)
	}
	return snap, nil
}

// SetScopePriority sets a replicated priority for a scope or pointer on partID.
func (g *QueueGroup) SetScopePriority(ctx context.Context, partID partition.PartitionID, epoch partition.OwnershipEpoch, req stqueue.SetScopePriorityReq) error {
	part, ctx, doneWrite, err := g.preparePrimaryWriteWithPostCommit(ctx, partID, epoch)
	if err != nil {
		return err
	}
	defer doneWrite()

	if err := g.flushPartitionIfNeeded(ctx, part); err != nil {
		return err
	}
	err = part.qv2.SetScopePriority(ctx, req)
	if err == nil {
		if g.readyHub != nil {
			g.readyHub.OnScopePriorityChanged(req.Level, req.ScopeID, req.Pointer)
		}
		g.syncPartitionReadyIntoHub(part)
	}
	return err
}

// PauseScope pauses readiness dispatch for a scope on partID.
func (g *QueueGroup) PauseScope(ctx context.Context, partID partition.PartitionID, epoch partition.OwnershipEpoch, req stqueue.PauseScopeReq) error {
	part, ctx, doneWrite, err := g.preparePrimaryWriteWithPostCommit(ctx, partID, epoch)
	if err != nil {
		return err
	}
	defer doneWrite()

	if err := g.flushPartitionIfNeeded(ctx, part); err != nil {
		return err
	}
	err = part.qv2.PauseScope(ctx, req)
	if err == nil {
		g.evictPausedPointersFromHub(part)
	}
	return err
}

// UnpauseScope unpauses readiness dispatch for a scope on partID.
func (g *QueueGroup) UnpauseScope(ctx context.Context, partID partition.PartitionID, epoch partition.OwnershipEpoch, req stqueue.PauseScopeReq) error {
	part, ctx, doneWrite, err := g.preparePrimaryWriteWithPostCommit(ctx, partID, epoch)
	if err != nil {
		return err
	}
	defer doneWrite()

	if err := g.flushPartitionIfNeeded(ctx, part); err != nil {
		return err
	}
	err = part.qv2.UnpauseScope(ctx, req)
	if err == nil {
		g.syncPartitionReadyIntoHub(part)
	}
	return err
}

// ReadLeasedPayload lazily resolves and returns the payload of an actively
// leased item on partID (linearizable primary read fenced by epoch).
func (g *QueueGroup) ReadLeasedPayload(ctx context.Context, partID partition.PartitionID, epoch partition.OwnershipEpoch, itemKey stqueue.ItemKey) ([]byte, error) {
	part, tok, err := g.preparePrimaryRead(ctx, partID, epoch)
	if err != nil {
		return nil, err
	}
	if g.deferEngineApply {
		if err := g.FlushPendingReplicatedContext(ctx); err != nil {
			return nil, err
		}
	}
	var payload []byte
	err = g.rt.WithEngine(func(shard.Engine) error {
		if part.retired.Load() {
			return engine.ErrFenced
		}
		var rerr error
		payload, rerr = part.qv2.ReadLeasedPayload(ctx, itemKey)
		return rerr
	})
	if err != nil {
		return nil, mapQueueGroupErr(err)
	}
	if err := part.CheckReadStillValid(tok); err != nil {
		return nil, err
	}
	return payload, nil
}

// GetItemPayload reads a queued or leased item's payload on partID without
// mutating queue state (linearizable primary read fenced by epoch).
func (g *QueueGroup) GetItemPayload(ctx context.Context, partID partition.PartitionID, epoch partition.OwnershipEpoch, ptr stqueue.PointerKey, itemKey stqueue.ItemKey) ([]byte, bool, error) {
	part, tok, err := g.preparePrimaryRead(ctx, partID, epoch)
	if err != nil {
		return nil, false, err
	}
	if g.deferEngineApply {
		if err := g.FlushPendingReplicatedContext(ctx); err != nil {
			return nil, false, err
		}
	}
	var (
		payload []byte
		found   bool
	)
	err = g.rt.WithEngine(func(shard.Engine) error {
		if part.retired.Load() {
			return engine.ErrFenced
		}
		var rerr error
		payload, found, rerr = part.qv2.GetItemPayload(ctx, ptr, itemKey)
		return rerr
	})
	if err != nil {
		return nil, false, mapQueueGroupErr(err)
	}
	if err := part.CheckReadStillValid(tok); err != nil {
		return nil, false, err
	}
	return payload, found, nil
}

// -----------------------------------------------------------------------------
// shardStore / followerStore / deferredApplyShard / Lifecycle methods
// -----------------------------------------------------------------------------

func (g *QueueGroup) SetReplicationHook(hook engine.ReplicationHook) {
	g.hookMu.Lock()
	g.repHook = hook
	g.hookMu.Unlock()
	if hook == nil {
		g.rt.SetReplicationHook(nil)
		return
	}
	if lsh, ok := hook.(localSyncReplicationHook); ok {
		g.rt.SetReplicationHook(&kvLocalSyncHookAdapter{base: hook, inner: lsh})
		return
	}
	g.rt.SetReplicationHook(&kvRepHookAdapter{inner: hook})
}

func (g *QueueGroup) SetTail(tail *Tail) {
	if tail == nil {
		g.rt.SetTail(nil)
		return
	}
	g.rt.SetTail(kvTailAdapter{tail: tail})
}

func (g *QueueGroup) EnableCommitTracking(enabled bool) {
	g.rt.SetCommitTracking(enabled)
}

func (g *QueueGroup) SetReadCommitWaiter(fn engine.ReadCommitWaiter) {
	g.hookMu.Lock()
	g.readCommitWaiter = fn
	g.hookMu.Unlock()
	if fn == nil {
		g.rt.SetReadCommitWaiter(nil)
		return
	}
	g.rt.SetReadCommitWaiter(&kvReadWaiterAdapter{inner: fn})
}

func (g *QueueGroup) CommittedLSN() uint64 {
	if g.rt == nil {
		return 0
	}
	return g.rt.CommittedLSN()
}

func (g *QueueGroup) AppliedLSN() uint64 {
	if g.rt == nil {
		return g.appliedGroupLSN.Load()
	}
	return g.rt.AppliedLSN()
}

func (g *QueueGroup) SetCommittedLSN(lsn uint64) {
	if g.rt.Closed() || lsn == 0 {
		return
	}
	if lsn <= g.rt.CommittedLSN() {
		if g.rt.AppliedLSN() < lsn {
			g.rt.SetCommittedLSN(lsn)
			if !g.deferEngineApply {
				_ = g.PersistAndApplyCommitted()
			}
		}
		return
	}
	g.rt.SetCommittedLSN(lsn)
	if !g.deferEngineApply {
		_ = g.PersistAndApplyCommitted()
	}
}

func (g *QueueGroup) LastApplyError() error {
	g.statsMu.Lock()
	err := g.lastApplyErr
	g.statsMu.Unlock()
	if err != nil {
		return err
	}
	return g.rt.UnhealthyError()
}

func (g *QueueGroup) UnhealthyError() error {
	return g.rt.UnhealthyError()
}

func (g *QueueGroup) HasPendingReclaim() bool { return g.rt.HasPendingReclaim() }

func (g *QueueGroup) HasPendingApply() bool {
	if g.rt.Closed() || g.rt.Installing() || g.rt.NeedsCatchup() {
		return false
	}
	if g.rt.UnhealthyError() != nil {
		return false
	}
	g.statsMu.Lock()
	lastErr := g.lastApplyErr
	g.statsMu.Unlock()
	if lastErr != nil {
		return true
	}
	target := g.rt.CommittedLSN()
	if g.wal != nil {
		if persisted := g.wal.PersistedCommittedLSN(g.groupID); persisted < target {
			target = persisted
		}
	}
	return g.appliedGroupLSN.Load() < target
}

func (g *QueueGroup) NotifyPersistedCommit() {
	if !g.deferEngineApply {
		return
	}
	g.rt.NotifyPersistedCommit()
}

func (g *QueueGroup) HasUnpersistedCommit() bool { return g.rt.HasUnpersistedCommit() }

func (g *QueueGroup) SyncDurableCommitToWAL() { g.rt.SyncDurableCommitToWAL() }

func (g *QueueGroup) NeedsCommitPersistToUnblock(walCommitted, walPersisted uint64) bool {
	return walCommitted > walPersisted && !g.HasPendingApply()
}

func (g *QueueGroup) NeedsPersistedNotify(_ uint64) bool { return g.HasPendingApply() }

func (g *QueueGroup) TracesCommitPersist() bool { return false }

func (g *QueueGroup) OnCommitPersisted(_ uint64) {
	if g.HasPendingApply() {
		g.NotifyPersistedCommit()
	}
}

func (g *QueueGroup) ApplyPersisted(persistedLSN uint64) error {
	if g.rt.Closed() {
		return engine.ErrEngineClosed
	}
	gen := g.rt.ResetGen()
	if hookPtr := g.beforeApplyHook.Load(); hookPtr != nil && *hookPtr != nil {
		(*hookPtr)()
	}
	err := g.applyPersistedWithGen(persistedLSN, gen)
	if hookPtr := g.afterApplyHook.Load(); hookPtr != nil && *hookPtr != nil {
		(*hookPtr)()
	}
	return mapQueueGroupErr(err)
}

func (g *QueueGroup) applyPersistedWithGen(persistedLSN, gen uint64) error {
	if g.rt.Closed() {
		return engine.ErrEngineClosed
	}
	if err := g.rt.UnhealthyError(); err != nil {
		return err
	}
	if persistedLSN == 0 {
		return nil
	}
	for {
		progressed, needRetry, err := g.rt.StepApplyUpToWithGen(context.Background(), persistedLSN, gen)
		if err != nil {
			return err
		}
		if needRetry || !progressed || g.rt.ResetGen() != gen {
			return nil
		}
		target := min(persistedLSN, g.rt.CommittedLSN())
		if g.wal != nil {
			if p := g.wal.PersistedCommittedLSN(g.groupID); p < target {
				target = p
			}
		}
		if g.rt.AppliedLSN() >= target {
			return nil
		}
	}
}

func (g *QueueGroup) PersistAndApplyCommitted() error {
	if g.rt.Closed() {
		return engine.ErrEngineClosed
	}
	if err := g.rt.UnhealthyError(); err != nil {
		return err
	}
	target := g.rt.CommittedLSN()
	if target == 0 {
		return nil
	}
	if g.wal != nil && g.rt.DurableLSN() < target {
		if err := g.rt.FlushWAL(); err != nil {
			return mapQueueGroupErr(err)
		}
	}
	return mapQueueGroupErr(g.rt.PersistCommitAndApply(context.Background(), target))
}

func (g *QueueGroup) ApplyWALRecords(recs []wal.Record) error {
	return mapQueueGroupErr(g.rt.ApplyLocalWALRecords(recs))
}

func (g *QueueGroup) ApplyReplicated(recs []wal.Record) error {
	if len(recs) == 0 {
		return nil
	}
	return g.ApplyReplicatedWithCommit(recs, math.MaxUint64)
}

func (g *QueueGroup) ApplyReplicatedWithCommit(recs []wal.Record, leaderCommittedLSN uint64) error {
	if g.rt.Closed() {
		return engine.ErrEngineClosed
	}
	if err := g.rt.UnhealthyError(); err != nil {
		return err
	}
	if len(recs) > 0 {
		if err := g.rt.AppendReplicated(recs); err != nil {
			return mapQueueGroupErr(err)
		}
	}
	if leaderCommittedLSN > 0 {
		g.rt.AdvanceCommit(leaderCommittedLSN)
		if !g.deferEngineApply {
			if err := g.PersistAndApplyCommitted(); err != nil {
				return err
			}
		}
	}
	return nil
}

func (g *QueueGroup) StageReplicated(recs []wal.Record) (shard.ReplicatedStage, error) {
	if g.rt.Closed() {
		return shard.ReplicatedStage{}, engine.ErrEngineClosed
	}
	if err := g.rt.UnhealthyError(); err != nil {
		return shard.ReplicatedStage{}, err
	}
	st, err := g.rt.StageReplicated(recs)
	if err != nil {
		return shard.ReplicatedStage{}, mapQueueGroupErr(err)
	}
	return st, nil
}

func (g *QueueGroup) WaitReplicatedDurable(stage shard.ReplicatedStage) error {
	return mapQueueGroupErr(g.rt.WaitReplicatedDurable(stage))
}

func (g *QueueGroup) CompleteReplicatedWithCommit(stage shard.ReplicatedStage, leaderCommittedLSN uint64) error {
	if g.rt.Closed() {
		return engine.ErrEngineClosed
	}
	if err := g.rt.UnhealthyError(); err != nil {
		return err
	}
	if err := g.rt.CompleteReplicatedWithCommit(stage, leaderCommittedLSN); err != nil {
		return mapQueueGroupErr(err)
	}
	if leaderCommittedLSN > 0 && !g.deferEngineApply {
		if err := g.PersistAndApplyCommitted(); err != nil {
			return err
		}
	}
	return nil
}

func (g *QueueGroup) FlushPendingReplicated() error {
	return g.PersistAndApplyCommitted()
}

// FlushPendingUpToContext persists and applies committed records strictly up to
// min(targetLSN, CommittedLSN()) rather than chasing a moving CommittedLSN().
func (g *QueueGroup) FlushPendingUpToContext(ctx context.Context, targetLSN uint64) error {
	if ctx == nil {
		ctx = context.Background()
	}
	if err := ctx.Err(); err != nil {
		return contextCauseOrErr(ctx)
	}
	if g.rt.Closed() {
		return engine.ErrEngineClosed
	}
	if g.rt.Wiping() {
		return engine.ErrFenced
	}
	if err := g.rt.UnhealthyError(); err != nil {
		return err
	}
	if g.rt.Installing() || g.rt.NeedsCatchup() {
		return ErrNeedCatchup
	}
	if targetLSN == 0 {
		return nil
	}
	startResetGen := g.rt.ResetGen()
	for {
		if err := ctx.Err(); err != nil {
			return contextCauseOrErr(ctx)
		}
		if g.rt.Closed() {
			return engine.ErrEngineClosed
		}
		if g.rt.Wiping() || g.rt.ResetGen() != startResetGen {
			return engine.ErrFenced
		}
		if err := g.rt.UnhealthyError(); err != nil {
			return err
		}
		if g.rt.Installing() || g.rt.NeedsCatchup() {
			return ErrNeedCatchup
		}
		needTarget := min(targetLSN, g.rt.CommittedLSN())
		if needTarget == 0 || g.appliedGroupLSN.Load() >= needTarget {
			return nil
		}

		if g.rt.PersistedCommittedLSN() < needTarget {
			if err := g.persistCommitCoalesced(ctx, needTarget); err != nil {
				return mapQueueGroupErr(err)
			}
		}

		if !g.deferEngineApply {
			// ApplyModeManual has no background runApplier goroutine; step apply directly.
			if g.rt.PersistedCommittedLSN() >= needTarget {
				progressed, needRetry, err := g.rt.StepApplyUpTo(ctx, needTarget)
				if err != nil {
					return mapQueueGroupErr(err)
				}
				if g.appliedGroupLSN.Load() >= needTarget {
					return nil
				}
				if progressed && !needRetry {
					continue
				}
			}
			timer := time.NewTimer(time.Millisecond)
			select {
			case <-timer.C:
			case <-ctx.Done():
				timer.Stop()
				return contextCauseOrErr(ctx)
			}
			continue
		}

		waitCh := g.appliedWaitChan()
		if g.appliedGroupLSN.Load() >= needTarget {
			return nil
		}
		if g.rt.Closed() {
			return engine.ErrEngineClosed
		}
		if g.rt.Wiping() || g.rt.ResetGen() != startResetGen {
			return engine.ErrFenced
		}
		if err := g.rt.UnhealthyError(); err != nil {
			return err
		}
		if err := g.nonTransientApplyErr(); err != nil && g.appliedGroupLSN.Load() < needTarget {
			return mapQueueGroupErr(err)
		}
		g.rt.WakeApplier()

		timer := time.NewTimer(5 * time.Millisecond)
		select {
		case <-waitCh:
			timer.Stop()
		case <-timer.C:
		case <-ctx.Done():
			timer.Stop()
			return contextCauseOrErr(ctx)
		}
	}
}

func (g *QueueGroup) FlushPendingReplicatedContext(ctx context.Context) error {
	if ctx == nil {
		ctx = context.Background()
	}
	if err := ctx.Err(); err != nil {
		return contextCauseOrErr(ctx)
	}
	if g.rt.Closed() {
		return engine.ErrEngineClosed
	}
	if err := g.rt.UnhealthyError(); err != nil {
		return err
	}
	if g.rt.Installing() || g.rt.NeedsCatchup() {
		return ErrNeedCatchup
	}

	target := g.rt.CommittedLSN()
	if target == 0 {
		return nil
	}
	for {
		if err := ctx.Err(); err != nil {
			return contextCauseOrErr(ctx)
		}
		if g.rt.Closed() {
			return engine.ErrEngineClosed
		}
		if err := g.rt.UnhealthyError(); err != nil {
			return err
		}
		if g.rt.Installing() || g.rt.NeedsCatchup() {
			return ErrNeedCatchup
		}
		needTarget := min(target, g.rt.CommittedLSN())
		if needTarget == 0 || g.rt.AppliedLSN() >= needTarget {
			return nil
		}

		done, getErr, _, ok := g.rt.StartOrJoinSharedFlush(g.FlushPendingReplicated)
		if !ok {
			return engine.ErrEngineClosed
		}

		select {
		case <-done:
			if err := getErr(); err != nil {
				return err
			}
			if g.rt.Closed() {
				return engine.ErrEngineClosed
			}
			if err := g.rt.UnhealthyError(); err != nil {
				return err
			}
			if g.rt.Installing() || g.rt.NeedsCatchup() {
				return ErrNeedCatchup
			}
			needTarget = min(target, g.rt.CommittedLSN())
			if needTarget == 0 || g.rt.AppliedLSN() >= needTarget {
				return nil
			}
			timer := time.NewTimer(time.Millisecond)
			select {
			case <-timer.C:
			case <-ctx.Done():
				timer.Stop()
				return contextCauseOrErr(ctx)
			}
		case <-ctx.Done():
			return contextCauseOrErr(ctx)
		}
	}
}

func (g *QueueGroup) TruncateUnappliedSuffix(anchorLSN, anchorTerm, anchorHash uint64) error {
	if err := g.rt.Truncate(anchorTerm, anchorLSN, anchorHash); err != nil {
		return mapTruncateErr(err)
	}
	return nil
}

func (g *QueueGroup) TruncateWAL(targetTerm, targetLSN, targetHash uint64) error {
	if g.rt.Closed() {
		return engine.ErrEngineClosed
	}
	if !g.rt.Fenced() {
		return ErrNotFenced
	}
	if err := g.rt.Truncate(targetTerm, targetLSN, targetHash); err != nil {
		return mapTruncateErr(err)
	}
	return nil
}

func (g *QueueGroup) AppendShardTruncate(targetTerm, targetLSN, targetHash uint64) error {
	return g.TruncateWAL(targetTerm, targetLSN, targetHash)
}

func (g *QueueGroup) AppendShardReset(term, lsn, prefixHash uint64) error {
	return mapQueueGroupErr(g.rt.AppendShardReset(term, lsn, prefixHash))
}

func (g *QueueGroup) RebuildFromWAL(maxLSN uint64) error {
	err := g.rt.RollbackOverlayOrCatchup(maxLSN)
	if err != nil {
		if errors.Is(err, shard.ErrNeedsCatchup) {
			return fmt.Errorf("%w: %w", ErrNeedCatchup, err)
		}
		return mapQueueGroupErr(err)
	}
	return nil
}

func (g *QueueGroup) Fence() (term, lastLSN, prefixHash uint64, err error) {
	term, lastLSN, prefixHash, err = g.rt.Fence()
	g.SetRole(queueengine.RoleFollower)
	g.closeAllPartSnapReads()
	if g.readyHub != nil {
		g.readyHub.WakeAll()
	}
	if g.cfg.OnLifecycleChange != nil {
		g.cfg.OnLifecycleChange()
	}
	return term, lastLSN, prefixHash, mapQueueGroupErr(err)
}

func (g *QueueGroup) SetFenced(fenced bool) {
	g.rt.SetFenced(fenced)
	if fenced {
		g.SetRole(queueengine.RoleFollower)
		g.closeAllPartSnapReads()
	} else {
		g.SetRole(queueengine.RolePrimary)
		if g.Role() == queueengine.RolePrimary {
			_ = g.SyncReadyHub(context.Background())
		}
	}
	if g.cfg.OnLifecycleChange != nil {
		g.cfg.OnLifecycleChange()
	}
}

func (g *QueueGroup) Unfence(newTerm uint64) {
	if err := g.rt.Unfence(newTerm); err == nil {
		g.setPartitionShardTerm(newTerm)
		g.SetRole(queueengine.RolePrimary)
		if g.Role() == queueengine.RolePrimary {
			_ = g.SyncReadyHub(context.Background())
		}
		if g.cfg.OnLifecycleChange != nil {
			g.cfg.OnLifecycleChange()
		}
	}
}

func (g *QueueGroup) UnfenceFollower(newTerm uint64) {
	g.SetRole(queueengine.RoleFollower)
	g.closeAllPartSnapReads()
	_ = g.rt.UnfenceFollower(newTerm)
	if g.cfg.OnLifecycleChange != nil {
		g.cfg.OnLifecycleChange()
	}
}

func (g *QueueGroup) IsFenced() bool {
	if g.rt == nil {
		return true
	}
	return g.rt.Fenced()
}

func (g *QueueGroup) FlushWAL() error { return mapQueueGroupErr(g.rt.FlushWAL()) }

func (g *QueueGroup) AppendTermBarrier(term uint64) (uint64, error) {
	lsn, err := g.rt.AppendTermBarrier(term)
	return lsn, mapQueueGroupErr(err)
}

func (g *QueueGroup) SetTerm(term uint64) {
	g.rt.SetTerm(term)
	g.setPartitionShardTerm(term)
}

func (g *QueueGroup) setPartitionShardTerm(term uint64) {
	if term == 0 {
		return
	}
	g.roleMu.Lock()
	parts := g.sortedPartitionsSnapshot()
	for _, p := range parts {
		if p.qv2 != nil {
			p.qv2.SetShardTerm(term)
		}
	}
	g.roleMu.Unlock()
}
func (g *QueueGroup) Term() uint64 { return g.rt.Term() }

func (g *QueueGroup) DurableLSN() uint64 {
	if g.wal == nil {
		return g.rt.DurableLSN()
	}
	if g.wal.PerShardLSN() {
		return g.wal.ShardDurableLSN(g.groupID)
	}
	return g.wal.DurableLSN()
}

func (g *QueueGroup) WALState() (term, durableLSN, stagedLSN, prefixHash uint64) {
	return g.rt.WALState()
}

func (g *QueueGroup) NeedsCatchup() bool {
	if g.rt == nil {
		return false
	}
	return g.rt.NeedsCatchup()
}

func (g *QueueGroup) EscalateStuckFenced() (bool, error) {
	escalated, err := g.rt.EscalateStuckFenced()
	return escalated, mapQueueGroupErr(err)
}

func (g *QueueGroup) ReclaimWAL() error {
	ctx, cancel := withClockTimeout(context.Background(), g.clock, defaultQueueGroupReclaimTimeout)
	defer cancel()
	return g.ReclaimWALContext(ctx)
}

func (g *QueueGroup) ReclaimWALContext(ctx context.Context) error {
	if g.rt.Closed() {
		return engine.ErrEngineClosed
	}
	g.EvictExpiredMigrationSessions()
	if g.wal == nil || g.walCoord == nil {
		return nil
	}
	return mapQueueGroupErr(g.rt.ReclaimWAL(ctx))
}

func (g *QueueGroup) Close() error {
	g.closePrimaryAbortCh()
	g.notifyApplied()
	for _, p := range g.sortedPartitionsSnapshot() {
		p.clearClaimReplay()
		p.signalWake()
	}
	err := g.rt.Close()
	g.notifyApplied()
	g.priorityParts.Store(nil)
	// Clear ReadyHub + ptrToPart AFTER g.rt.Close() completes (once g.rt.Closed()
	// is permanently true and in-flight publishers/appliers have drained) so a
	// racing publisher can never re-insert entries into a shared ReadyHub.
	func() {
		g.readyPublishMu.Lock()
		defer g.readyPublishMu.Unlock()
		g.clearReadyHubLocked()
	}()
	if g.readyHub != nil {
		g.readyHub.ClearPriorityResolvers()
		g.readyHub.WakeAll()
		if g.ownsReadyHub {
			g.readyHub.Close()
		}
	}
	return err
}

func (g *QueueGroup) recordFlushStats(err error) {
	if err == nil ||
		errors.Is(err, context.DeadlineExceeded) ||
		errors.Is(err, context.Canceled) ||
		errors.Is(err, engine.ErrEngineClosed) {
		return
	}
	g.flushErrors.Add(1)
	msg := err.Error()
	g.lastFlushMsg.Store(&msg)
	if shouldLog, consecutive, suppressed := g.flushErrWarn.Fail(g.clock.MonoNow(), g.clock.Now(), err); shouldLog {
		g.log().Warn("cluster: queuegroup flush failed",
			"group_id", g.groupID,
			"err", err,
			"consecutive", consecutive,
			"suppressed", suppressed,
		)
	}
}

// -----------------------------------------------------------------------------
// queueGroupEngine: implements shard.Engine + optional capabilities
// -----------------------------------------------------------------------------

type queueGroupEngine struct {
	group *QueueGroup
}

var (
	_ shard.Engine                  = (*queueGroupEngine)(nil)
	_ shard.InstallMarkerStore      = (*queueGroupEngine)(nil)
	_ shard.QuarantineMarkerStore   = (*queueGroupEngine)(nil)
	_ shard.BackgroundErrorChecker  = (*queueGroupEngine)(nil)
	_ shard.SnapshotInstallVerifier = (*queueGroupEngine)(nil)
	_ shard.SnapshotCutVerifier     = (*queueGroupEngine)(nil)
	_ shard.SnapshotInstallAborter  = (*queueGroupEngine)(nil)
	_ shard.LocalDataKeeper         = (*queueGroupEngine)(nil)
)

func (e *queueGroupEngine) Staging() shard.Staging { return e.group.staging }

func (e *queueGroupEngine) SpillForHeadroom(_ context.Context, _ uint64) error { return nil }

func (e *queueGroupEngine) Checkpoint(ctx context.Context, _ uint64, _ func(uint64) (uint64, error)) shard.CheckpointResult {
	covered, err := e.group.checkpointAllPartitions(ctx)
	if err != nil {
		return shard.CheckpointResult{Err: err}
	}
	return shard.CheckpointResult{CoveredLSN: covered}
}

func (e *queueGroupEngine) Recover(ctx context.Context) (uint64, error) {
	g := e.group
	if ctx == nil {
		ctx = context.Background()
	}
	var (
		gm  pebblepool.GroupMeta
		ok  bool
		err error
	)
	if g.pebbleDB != nil {
		gm, ok, err = g.pebbleDB.ReadGroupMeta(g.groupID)
	} else if g.memDB != nil {
		if err := g.loadMemGroupSnap(ctx); err != nil {
			return 0, err
		}
		gm, ok, err = g.memDB.ReadGroupMeta(g.groupID)
	} else {
		return 0, engine.ErrEngineClosed
	}
	if err != nil {
		return 0, err
	}
	var recoveredLSN uint64
	if ok {
		recoveredLSN = gm.AppliedGroupLSN
	}
	return g.reopenAllPartitionsFromDB(ctx, nil, recoveredLSN)
}

func (e *queueGroupEngine) OpenInstalledSnapshot(_ context.Context, _ shard.SnapshotCutManifest) (any, error) {
	if e.group.rt != nil && !e.group.rt.Installing() {
		return nil, errors.New("cluster: queuegroup snapshot install is not active")
	}
	return e.group.openStagedGroupSnapshot()
}

func (e *queueGroupEngine) VerifyCut(ctx context.Context, manifest shard.SnapshotCutManifest, opened any) (uint64, error) {
	snap, ok := opened.(*openedQueueGroupSnapshot)
	if !ok || snap == nil {
		return 0, fmt.Errorf("cluster: unexpected opened queuegroup snapshot type %T", opened)
	}
	return e.group.commitGroupSnapshotInstall(ctx, manifest.SnapLSN, snap)
}

func (e *queueGroupEngine) VerifyInstalledSnapshot(ctx context.Context, expectedLSN uint64) (uint64, error) {
	manifest := shard.SnapshotCutManifest{SnapLSN: expectedLSN}
	opened, err := e.OpenInstalledSnapshot(ctx, manifest)
	if err != nil {
		return 0, err
	}
	return e.VerifyCut(ctx, manifest, opened)
}

func (e *queueGroupEngine) HasInstallMarker() (bool, error) { return e.group.hasInstallMarker() }
func (e *queueGroupEngine) WriteInstallMarker() error       { return e.group.writeInstallMarker() }
func (e *queueGroupEngine) RemoveInstallMarker() error      { return e.group.removeInstallMarker() }

func (e *queueGroupEngine) HasQuarantineMarker() (bool, error) { return false, nil }
func (e *queueGroupEngine) WriteQuarantineMarker() error       { return nil }
func (e *queueGroupEngine) RemoveQuarantineMarker() error      { return nil }

func (e *queueGroupEngine) QuarantineLocal(_, _ uint64) error {
	return e.group.hideAndResetGroupInDB(context.Background())
}

func (e *queueGroupEngine) WipeLocal() error {
	if err := e.group.hideAndResetGroupInDB(context.Background()); err != nil {
		return err
	}
	if e.group.rt != nil && e.group.rt.Installing() {
		e.group.prepareInstallStaging()
	}
	return nil
}

func (e *queueGroupEngine) KeepFS() sys.FileStore { return normalizeFileStore(e.group.metaFS) }

func (e *queueGroupEngine) KeepLocal() error {
	e.group.closeAllMigrationSessions()
	e.group.closeAllPartitions()
	e.group.resetGroupMemory()
	return nil
}

// KeptSummary reads group and partition checkpoint LSNs strictly read-only
// without opening partitions or mutating files on disk.
func (e *queueGroupEngine) KeptSummary() (uint64, map[string]uint64) {
	g := e.group
	var (
		ckpt    uint64
		entries []pebblepool.PartitionEntry
	)
	if g.pebbleDB != nil {
		if gm, ok, err := g.pebbleDB.ReadGroupMeta(g.groupID); err == nil && ok {
			ckpt = gm.AppliedGroupLSN
		}
		entries, _ = g.pebbleDB.ListPartitions(g.groupID)
	} else if g.memDB != nil {
		if gm, ok, err := g.memDB.ReadGroupMeta(g.groupID); err == nil && ok {
			ckpt = gm.AppliedGroupLSN
		}
		entries, _ = g.memDB.ListPartitions(g.groupID)
	}
	lsns := make(map[string]uint64, len(entries))
	for _, ent := range entries {
		lsns[strconv.FormatUint(uint64(ent.PartitionID), 10)] = ent.Meta.AppliedGroupLSN
	}
	for _, p := range g.sortedPartitionsSnapshot() {
		p.mu.RLock()
		k := strconv.FormatUint(uint64(p.partID), 10)
		if p.ckptGroupLSN > lsns[k] {
			lsns[k] = p.ckptGroupLSN
		}
		p.mu.RUnlock()
	}
	return ckpt, lsns
}

func (e *queueGroupEngine) OnInstallRollback() {
	e.group.clearInstallStaging()
}

func (e *queueGroupEngine) AbortSnapshotInstall() error {
	e.group.clearInstallStaging()
	if err := e.group.hideAndResetGroupInDB(context.Background()); err != nil {
		e.group.log().Error("statestore: failed to wipe local queuegroup during aborted snapshot install",
			"group_id", e.group.groupID, "err", err)
		return err
	}
	return nil
}

func (e *queueGroupEngine) BackgroundError() error {
	if e.group.pebbleDB != nil {
		return e.group.pebbleDB.BackgroundError()
	}
	return nil
}

func (e *queueGroupEngine) ClassifyError(err error) (shard.ErrorClass, bool) {
	if err == nil {
		return shard.ClassNone, false
	}
	if pebble.IsCorruptionError(err) ||
		errors.Is(err, pebble.ErrCorruption) ||
		errors.Is(err, pebble.ErrReadOnly) ||
		errors.Is(err, pebblepool.ErrCorruptMeta) ||
		errors.Is(err, coldlog.ErrCorruptSegment) ||
		errors.Is(err, coldlog.ErrColdHalted) ||
		errors.Is(err, queueengine.ErrCorruptCheckpoint) ||
		errors.Is(err, queueengine.ErrCorruptOp) ||
		errors.Is(err, io.ErrUnexpectedEOF) ||
		errors.Is(err, engine.ErrInstallMarkerIndeterminate) ||
		errors.Is(err, ErrIncompatibleFormat) {
		return shard.ClassFatalStorage, true
	}
	if errors.Is(err, engine.ErrEngineClosed) ||
		errors.Is(err, pebble.ErrClosed) ||
		errors.Is(err, pebblepool.ErrClosed) ||
		errors.Is(err, coldlog.ErrClosed) ||
		errors.Is(err, stqueue.ErrClosed) ||
		errors.Is(err, engine.ErrFenced) ||
		errors.Is(err, engine.ErrMutationOutcomeUnknown) ||
		errors.Is(err, engine.ErrNeedCatchup) ||
		errors.Is(err, ErrNeedCatchup) ||
		errors.Is(err, coldlog.ErrNeedsCatchup) ||
		errors.Is(err, ErrNotPrimary) ||
		errors.Is(err, queueengine.ErrNotPrimary) ||
		errors.Is(err, ErrCatchupAborted) {
		return shard.ClassRuntimeControl, true
	}
	if errors.Is(err, ErrNotFenced) ||
		errors.Is(err, ErrInvalidMessage) ||
		errors.Is(err, engine.ErrSuffixAlreadyApplied) ||
		errors.Is(err, ErrPartFrozen) ||
		errors.Is(err, ErrPartStaleEpoch) ||
		errors.Is(err, ErrPartFutureEpoch) ||
		errors.Is(err, ErrPartNotFound) ||
		errors.Is(err, ErrPartReclaimed) {
		return shard.ClassCallerValidation, true
	}
	return shard.ClassNone, false
}

func (e *queueGroupEngine) Close() error {
	e.group.releaseAllGroupSnapPins()
	e.group.closeAllMigrationSessions()
	e.group.clearInstallStaging()
	e.group.closeAllPartitions()
	if e.group.markerMgr != nil {
		return e.group.markerMgr.Close()
	}
	return nil
}

// -----------------------------------------------------------------------------
// queueGroupStaging: implements shard.Staging for multi-partition RecPartitionBatch
// -----------------------------------------------------------------------------

type queueGroupStaging struct {
	group *QueueGroup
}

var _ shard.Staging = (*queueGroupStaging)(nil)

func (s *queueGroupStaging) Admit(items []shard.AdmitItem) (bool, error) {
	if len(items) == 0 {
		return true, nil
	}
	g := s.group
	budget := g.maxOverlayBytes.Load()
	baseUsed := g.OverlayBytes()

	type batchItem struct {
		lsn     uint64
		partID  partition.PartitionID
		cost    int64
		lastSeq partition.PartitionSeq
	}
	var (
		inBatch     []batchItem
		inBatchCost int64
		prevSeqByP  = make(map[partition.PartitionID]partition.PartitionSeq)
	)

	getPrevSeq := func(pid partition.PartitionID) partition.PartitionSeq {
		if seq, ok := prevSeqByP[pid]; ok {
			return seq
		}
		if p := g.partition(pid); p != nil {
			p.mu.RLock()
			seq := max(p.lastStagedPartSeq, p.committedSeq, p.appliedPartSeq)
			p.mu.RUnlock()
			if p.qv2 != nil {
				seq = max(seq, p.qv2.AdmissionSeq())
			}
			prevSeqByP[pid] = seq
			return seq
		}
		prevSeqByP[pid] = 0
		return 0
	}

	truncateTracked := func(anchorLSN uint64) {
		kept := inBatch[:0]
		var keptCost int64
		clear(prevSeqByP)
		for _, item := range inBatch {
			if item.lsn <= anchorLSN {
				kept = append(kept, item)
				keptCost += item.cost
				prevSeqByP[item.partID] = item.lastSeq
			}
		}
		inBatch = kept
		inBatchCost = keptCost
		parts := g.sortedPartitionsSnapshot()
		if anchorLSN == 0 {
			baseUsed = 0
			for _, p := range parts {
				if _, has := prevSeqByP[p.partID]; !has {
					prevSeqByP[p.partID] = p.durableAppliedSeq()
				}
			}
		} else {
			for _, p := range parts {
				if _, has := prevSeqByP[p.partID]; !has {
					prevSeqByP[p.partID] = g.partSeqAtLSN(p, anchorLSN)
				}
			}
		}
	}

	for i := range items {
		it := &items[i]
		switch it.Kind {
		case shard.AdmitShardReset, shard.AdmitShardTruncate:
			truncateTracked(it.AnchorLSN)
		case shard.AdmitTermBarrier:
			if len(it.Payload) > 0 {
				if _, err := wal.DecodeTermBarrier(it.Payload); err != nil {
					return false, err
				}
			}
		case shard.AdmitEngineRecord:
			env, err := partition.DecodeEnvelope(it.Payload, true)
			if err != nil {
				return false, err
			}
			if isQueuePartControlPayload(env.Payload) {
				ctrl, err := decodeQueuePartControlPayload(env.Payload)
				if err != nil {
					return false, err
				}
				if g.isStaleControlRecord(env.PartitionID, ctrl) {
					continue
				}
				if ctrl.op == qPartOpSnapInstall {
					if err := g.validateSnapInstallLocalData(env.PartitionID, ctrl); err != nil {
						return false, err
					}
					if cur := getPrevSeq(env.PartitionID); ctrl.snapSeq > cur {
						prevSeqByP[env.PartitionID] = ctrl.snapSeq
					}
				} else if ctrl.op == qPartOpActivate {
					curSeq := getPrevSeq(env.PartitionID)
					if ctrl.expectedSeq > 0 && curSeq < ctrl.expectedSeq {
						return false, fmt.Errorf("%w: follower missing partition %d data for activate (have seq=%d, expected=%d)",
							shard.ErrNeedsCatchup, env.PartitionID, curSeq, ctrl.expectedSeq)
					}
					if ctrl.expectedSeq > curSeq {
						prevSeqByP[env.PartitionID] = ctrl.expectedSeq
					}
				}
				continue
			}

			lastSeq, err := env.LastSeq()
			if err != nil {
				return false, err
			}
			if isQueuePartOutboxPayload(env.Payload) {
				if _, err := decodeOutboxBatchPayload(env.Payload); err != nil {
					return false, err
				}
			} else {
				if err := queueengine.ValidateEnvelopeOps(env); err != nil {
					return false, err
				}
			}
			if g.isStaleDataRecord(env.PartitionID, env.OwnershipEpoch, lastSeq) {
				continue
			}
			prevSeq := getPrevSeq(env.PartitionID)
			if err := partition.ValidateContiguousNextSeq(prevSeq, env.FirstSeq); err != nil {
				return false, fmt.Errorf("cluster: queuegroup admit PartitionSeq %d after %d for part %d at LSN %d: %w",
					env.FirstSeq, prevSeq, env.PartitionID, it.LSN, err)
			}
			cost := int64(len(it.Payload))
			prevSeqByP[env.PartitionID] = lastSeq
			if budget >= 0 {
				if cost > budget || baseUsed > budget-cost || inBatchCost > budget-cost-baseUsed {
					return false, nil
				}
				inBatchCost += cost
			}
			inBatch = append(inBatch, batchItem{
				lsn:     it.LSN,
				partID:  env.PartitionID,
				cost:    cost,
				lastSeq: lastSeq,
			})
		}
	}
	return true, nil
}

func (g *QueueGroup) partSeqAtLSN(p *queueGroupPartition, anchorLSN uint64) partition.PartitionSeq {
	seq := p.durableAppliedSeq()
	g.applyQMu.Lock()
	for i := range g.applyQueue {
		ent := &g.applyQueue[i]
		if ent.lsn > anchorLSN {
			break
		}
		if ent.skip || ent.partID != p.partID {
			continue
		}
		if ent.lastPartSeq > seq {
			seq = ent.lastPartSeq
		}
		if ent.kind == qApplyKindControl {
			switch ent.ctrl.op {
			case qPartOpSnapInstall:
				if ent.ctrl.snapSeq > seq {
					seq = ent.ctrl.snapSeq
				}
			case qPartOpActivate:
				if ent.ctrl.expectedSeq > seq {
					seq = ent.ctrl.expectedSeq
				}
			}
		}
	}
	g.applyQMu.Unlock()
	return seq
}

func (s *queueGroupStaging) Add(lsn uint64, payload []byte) error {
	g := s.group
	env, err := partition.DecodeEnvelope(payload, true)
	if err != nil {
		return err
	}
	env.GroupLSN = partition.GroupLSN(lsn)

	if isQueuePartControlPayload(env.Payload) {
		ctrl, err := decodeQueuePartControlPayload(env.Payload)
		if err != nil {
			return err
		}
		if g.isStaleControlRecord(env.PartitionID, ctrl) {
			g.enqueueApplyEntry(queueGroupApplyEntry{
				lsn:    lsn,
				partID: env.PartitionID,
				kind:   qApplyKindControl,
				skip:   true,
			})
			return nil
		}
		switch ctrl.op {
		case qPartOpInit:
			if _, err := g.ensurePartition(context.Background(), env.PartitionID, ctrl.epoch, false, 0); err != nil {
				return err
			}
		case qPartOpSnapInstall:
			if err := g.validateSnapInstallLocalData(env.PartitionID, ctrl); err != nil {
				return err
			}
			var p *queueGroupPartition
			if ctrl.snapSeq > 0 {
				p = g.partition(env.PartitionID)
			} else {
				p, err = g.ensurePartition(context.Background(), env.PartitionID, ctrl.snapEpoch, false, 0)
				if err != nil {
					return err
				}
			}
			if p != nil {
				p.mu.Lock()
				if ctrl.snapSeq > p.lastStagedPartSeq {
					p.lastStagedPartSeq = ctrl.snapSeq
				}
				p.mu.Unlock()
			}
		case qPartOpFreeze:
			if _, err := g.ensurePartition(context.Background(), env.PartitionID, ctrl.frozenEpoch, false, 0); err != nil {
				return err
			}
		case qPartOpActivate:
			p := g.partition(env.PartitionID)
			if ctrl.expectedSeq > 0 {
				var have partition.PartitionSeq
				if p != nil {
					have = p.currentLastSeq()
				}
				if p == nil || have < ctrl.expectedSeq {
					return fmt.Errorf("%w: follower missing partition %d data for activate in Add (have seq=%d, expected=%d)",
						shard.ErrNeedsCatchup, env.PartitionID, have, ctrl.expectedSeq)
				}
			} else {
				p, err = g.ensurePartition(context.Background(), env.PartitionID, ctrl.epoch, false, 0)
				if err != nil {
					return err
				}
			}
			if p != nil {
				p.mu.Lock()
				if ctrl.expectedSeq > p.lastStagedPartSeq {
					p.lastStagedPartSeq = ctrl.expectedSeq
				}
				p.mu.Unlock()
			}
		}
		g.enqueueApplyEntry(queueGroupApplyEntry{
			lsn:    lsn,
			partID: env.PartitionID,
			kind:   qApplyKindControl,
			ctrl:   ctrl,
		})
		return nil
	}

	lastSeq, err := env.LastSeq()
	if err != nil {
		return err
	}
	if g.isStaleDataRecord(env.PartitionID, env.OwnershipEpoch, lastSeq) {
		g.enqueueApplyEntry(queueGroupApplyEntry{
			lsn:    lsn,
			partID: env.PartitionID,
			kind:   qApplyKindQueue,
			skip:   true,
		})
		return nil
	}

	part, err := g.ensurePartition(context.Background(), env.PartitionID, env.OwnershipEpoch, false, 0)
	if err != nil {
		return err
	}

	kind := qApplyKindQueue
	if isQueuePartOutboxPayload(env.Payload) {
		kind = qApplyKindOutbox
		batch, err := decodeOutboxBatchPayload(env.Payload)
		if err != nil {
			return err
		}
		// Mirror staged outbox Pebble ops into outboxStaging so a promoted
		// follower under DeferEngineApply immediately sees unapplied sparse
		// outcomes and retired watermarks.
		if len(batch.pebbleOps) > 0 {
			part.outboxMu.Lock()
			var flushErr error
			if part.outboxStaging != nil {
				ov := part.outboxStaging.BeginRecord(lsn, nil)
				if rerr := applyOutboxPebbleOpsToWriter(ov, batch.pebbleOps); rerr == nil {
					flushErr = ov.Flush()
				} else {
					ov.Discard()
					flushErr = rerr
				}
				if flushErr == nil && g.rt != nil {
					part.outboxStagedResetGen = g.rt.ResetGen()
				}
			}
			part.outboxMu.Unlock()
			if flushErr != nil {
				return flushErr
			}
		}
	}

	part.mu.Lock()
	if lastSeq > part.lastStagedPartSeq {
		part.lastStagedPartSeq = lastSeq
	}
	part.mu.Unlock()

	g.enqueueApplyEntry(queueGroupApplyEntry{
		lsn:          lsn,
		partID:       env.PartitionID,
		kind:         kind,
		env:          env,
		lastPartSeq:  lastSeq,
		payloadBytes: int32(min(len(payload), math.MaxInt32)),
	})
	return nil
}

func (s *queueGroupStaging) SetLastLSN(lsn uint64) {
	g := s.group
	g.applyQMu.Lock()
	if lsn > g.lastStagedLSN {
		g.lastStagedLSN = lsn
	}
	g.applyQMu.Unlock()
}

func (s *queueGroupStaging) SetPersistedCommitLSN(lsn uint64) {
	for {
		cur := s.group.persistedCommitLSN.Load()
		if lsn <= cur || s.group.persistedCommitLSN.CompareAndSwap(cur, lsn) {
			return
		}
	}
}

func (s *queueGroupStaging) MinNonTruncatableLSN() uint64 {
	return max(s.group.appliedGroupLSN.Load(), s.group.persistedCommitLSN.Load())
}

func (s *queueGroupStaging) AdvanceCommit(lsn uint64) {
	g := s.group
	for {
		cur := g.committedLSN.Load()
		if lsn <= cur || g.committedLSN.CompareAndSwap(cur, lsn) {
			break
		}
	}
	g.applyCommittedControlUpTo(lsn)
}

func (s *queueGroupStaging) Apply(upTo uint64) shard.ApplyResult {
	g := s.group
	waitingOnStage, err := g.applyUpToTracked(upTo)
	if err == nil {
		g.statsMu.Lock()
		g.lastApplyErr = nil
		g.statsMu.Unlock()
		g.applyErrWarn.Succeed()
	} else {
		if !errors.Is(err, engine.ErrEngineClosed) &&
			!errors.Is(err, context.Canceled) &&
			!errors.Is(err, context.DeadlineExceeded) {
			g.statsMu.Lock()
			g.lastApplyErr = err
			g.statsMu.Unlock()
			g.applyErrors.Add(1)
			msg := err.Error()
			g.lastApplyMsg.Store(&msg)
			if shouldLog, consecutive, suppressed := g.applyErrWarn.Fail(g.clock.MonoNow(), g.clock.Now(), err); shouldLog {
				g.log().Warn("cluster: queuegroup apply persisted failed",
					"group_id", g.groupID,
					"target_lsn", upTo,
					"err", err,
					"consecutive", consecutive,
					"suppressed", suppressed,
				)
			}
		}
		g.notifyApplied()
	}
	return shard.ApplyResult{
		AppliedThrough: g.appliedGroupLSN.Load(),
		WaitingOnStage: waitingOnStage,
		Err:            err,
	}
}

func (g *QueueGroup) applyUpTo(upTo uint64) error {
	for {
		prev := g.appliedGroupLSN.Load()
		waiting, err := g.applyUpToTracked(upTo)
		if err != nil || waiting || g.appliedGroupLSN.Load() >= upTo || g.appliedGroupLSN.Load() <= prev {
			return err
		}
	}
}

func (g *QueueGroup) applyUpToTracked(upTo uint64) (waitingOnStage bool, err error) {
	if upTo == 0 {
		return false, nil
	}
	reqUpTo := upTo
	if inflight := g.stagingInFlightLSN.Load(); inflight > 0 && inflight <= upTo {
		upTo = inflight - 1
		waitingOnStage = true
	}
	if upTo <= g.appliedGroupLSN.Load() {
		return waitingOnStage && g.appliedGroupLSN.Load() < reqUpTo, nil
	}
	g.applyCommittedControlUpTo(upTo)

	const (
		maxParallelWindowEntries = 256
		maxParallelWindowBytes   = 4 << 20
		maxApplyStepEntries      = 256
		maxApplyStepBytes        = 4 << 20
	)
	var (
		stepEntries       int
		stepBytes         int64
		stepBudgetYielded bool
	)
	ctx := context.Background()
	for {
		if stepEntries >= maxApplyStepEntries || stepBytes >= maxApplyStepBytes {
			stepBudgetYielded = true
			break
		}
		var (
			head     queueGroupApplyEntry
			window   []queueGroupApplyEntry
			winBytes int64
		)
		g.applyQMu.Lock()
		if inflight := g.stagingInFlightLSN.Load(); inflight > 0 && inflight <= upTo {
			upTo = inflight - 1
			waitingOnStage = true
		}
		if len(g.applyQueue) == 0 || g.applyQueue[0].lsn > upTo {
			g.applyQMu.Unlock()
			break
		}
		head = g.applyQueue[0]
		if !head.skip && head.kind == qApplyKindQueue && len(g.applyQueue) > 1 {
			winLen := 1
			winBytes = int64(head.payloadBytes)
			multiPart := false
			for winLen < len(g.applyQueue) && winLen < maxParallelWindowEntries {
				e := &g.applyQueue[winLen]
				if e.lsn > upTo || e.skip || e.kind != qApplyKindQueue {
					break
				}
				if winBytes+int64(e.payloadBytes) > maxParallelWindowBytes {
					break
				}
				if e.partID != head.partID {
					multiPart = true
				}
				winBytes += int64(e.payloadBytes)
				winLen++
			}
			if multiPart {
				window = make([]queueGroupApplyEntry, winLen)
				copy(window, g.applyQueue[:winLen])
			}
		}
		g.applyQMu.Unlock()

		if len(window) > 0 {
			if err := g.applyParallelQueueWindow(ctx, window); err != nil {
				return waitingOnStage && g.appliedGroupLSN.Load() < reqUpTo, err
			}
			stepEntries += len(window)
			stepBytes += winBytes
			continue
		}

		if head.skip {
			if err := g.setDBGroupAppliedLSN(head.lsn); err != nil {
				return waitingOnStage && g.appliedGroupLSN.Load() < reqUpTo, err
			}
			g.advanceAppliedGroupLSN(head.lsn)
			g.popApplyHeads(1)
			stepEntries++
			stepBytes += int64(head.payloadBytes)
			continue
		}

		last := head.lsn
		var applyErr error
		switch head.kind {
		case qApplyKindControl:
			if err := g.applyControlEntryToEngine(head); err != nil {
				return waitingOnStage && g.appliedGroupLSN.Load() < reqUpTo, err
			}
		case qApplyKindQueue:
			last, applyErr = g.applyQueueEntriesToEngine(ctx, head, upTo)
		case qApplyKindOutbox:
			if err := g.applyOutboxEntryToEngine(ctx, head); err != nil {
				return waitingOnStage && g.appliedGroupLSN.Load() < reqUpTo, err
			}
		}

		if last != 0 {
			appliedCnt := int(last - head.lsn + 1)
			g.advanceAppliedGroupLSN(last)
			g.popApplyHeads(uint64(appliedCnt))
			stepEntries += appliedCnt
			stepBytes += int64(head.payloadBytes) * int64(appliedCnt)
		}
		if applyErr != nil {
			return waitingOnStage && g.appliedGroupLSN.Load() < reqUpTo, applyErr
		}
	}

	if stepBudgetYielded {
		return waitingOnStage && g.appliedGroupLSN.Load() < reqUpTo, nil
	}
	if inflight := g.stagingInFlightLSN.Load(); inflight > 0 && inflight <= upTo {
		upTo = inflight - 1
		waitingOnStage = true
	}
	if g.appliedGroupLSN.Load() < upTo {
		if err := g.setDBGroupAppliedLSN(upTo); err != nil {
			return waitingOnStage && g.appliedGroupLSN.Load() < reqUpTo, err
		}
		g.advanceAppliedGroupLSN(upTo)
	}
	return waitingOnStage && g.appliedGroupLSN.Load() < reqUpTo, nil
}

// applyParallelQueueWindow executes a contiguous multi-partition window of
// qApplyKindQueue records concurrently across distinct partitions while keeping
// per-partition order strict and advancing GroupMeta.AppliedGroupLSN contiguously
// only after all sibling partitions finish.
func (g *QueueGroup) applyParallelQueueWindow(ctx context.Context, window []queueGroupApplyEntry) error {
	type partSlice struct {
		partID         partition.PartitionID
		entries        []queueGroupApplyEntry
		appliedThrough uint64
		failLSN        uint64
		err            error
	}

	idxByPart := make(map[partition.PartitionID]int, 4)
	slicesByPart := make([]*partSlice, 0, 4)
	for i := range window {
		pid := window[i].partID
		idx, ok := idxByPart[pid]
		if !ok {
			idx = len(slicesByPart)
			idxByPart[pid] = idx
			slicesByPart = append(slicesByPart, &partSlice{partID: pid})
		}
		slicesByPart[idx].entries = append(slicesByPart[idx].entries, window[i])
	}

	const maxApplyWorkers = 8
	var sem chan struct{}
	if len(slicesByPart) > maxApplyWorkers {
		sem = make(chan struct{}, maxApplyWorkers)
	}
	var wg sync.WaitGroup
	wg.Add(len(slicesByPart))
	for _, ps := range slicesByPart {
		go func(ps *partSlice) {
			defer wg.Done()
			if sem != nil {
				sem <- struct{}{}
				defer func() { <-sem }()
			}
			ps.appliedThrough, ps.failLSN, ps.err = g.applyPartitionQueueSlice(ctx, ps.entries)
		}(ps)
	}
	wg.Wait()

	var (
		firstFailLSN uint64
		firstFailErr error
	)
	for _, ps := range slicesByPart {
		if ps.err != nil {
			if firstFailLSN == 0 || ps.failLSN < firstFailLSN {
				firstFailLSN = ps.failLSN
				firstFailErr = ps.err
			}
		}
	}

	if firstFailErr == nil {
		lastLSN := window[len(window)-1].lsn
		if err := g.setDBGroupAppliedLSN(lastLSN); err != nil {
			g.applyQMu.Lock()
			for i := 0; i < len(window) && i < len(g.applyQueue); i++ {
				if g.applyQueue[i].lsn == window[i].lsn {
					g.applyQueue[i].skip = true
				}
			}
			g.applyQMu.Unlock()
			return err
		}
		g.advanceAppliedGroupLSN(lastLSN)
		g.popApplyHeads(uint64(len(window)))
		return nil
	}

	appliedByPart := make(map[partition.PartitionID]uint64, len(slicesByPart))
	for _, ps := range slicesByPart {
		appliedByPart[ps.partID] = ps.appliedThrough
	}

	okPrefix := 0
	for okPrefix < len(window) && window[okPrefix].lsn < firstFailLSN {
		okPrefix++
	}
	g.applyQMu.Lock()
	for i := okPrefix; i < len(window) && i < len(g.applyQueue); i++ {
		if g.applyQueue[i].lsn == window[i].lsn && window[i].lsn <= appliedByPart[window[i].partID] {
			g.applyQueue[i].skip = true
		}
	}
	g.applyQMu.Unlock()

	if okPrefix > 0 {
		lastOK := window[okPrefix-1].lsn
		if derr := g.setDBGroupAppliedLSN(lastOK); derr == nil {
			g.advanceAppliedGroupLSN(lastOK)
			g.popApplyHeads(uint64(okPrefix))
		} else {
			g.applyQMu.Lock()
			for i := 0; i < okPrefix && i < len(g.applyQueue); i++ {
				if g.applyQueue[i].lsn == window[i].lsn {
					g.applyQueue[i].skip = true
				}
			}
			g.applyQMu.Unlock()
		}
	}
	return firstFailErr
}

// applyPartitionQueueSlice applies one partition's ordered entries inside a
// parallel multi-partition window, coalescing consecutive single-enqueue records
// for the same partition and deferring GroupMeta.AppliedGroupLSN updates until
// the parent window finishes contiguously.
func (g *QueueGroup) applyPartitionQueueSlice(ctx context.Context, entries []queueGroupApplyEntry) (appliedThrough uint64, failLSN uint64, err error) {
	const (
		maxCoalesceEntries = 64
		maxCoalesceBytes   = 1 << 20
	)
	for i := 0; i < len(entries); {
		ent := entries[i]
		if g.isStaleDataRecord(ent.partID, ent.env.OwnershipEpoch, ent.lastPartSeq) {
			if p := g.partition(ent.partID); p != nil {
				p.popStagedItemKeysThrough(ent.lsn)
			}
			appliedThrough = ent.lsn
			i++
			continue
		}
		part := g.partition(ent.partID)
		if part == nil || part.qv2 == nil {
			appliedThrough = ent.lsn
			i++
			continue
		}

		curMeta := part.poolMeta()
		part.mu.RLock()
		recovering := part.recovering
		hasBase := part.partFS == nil || part.ckptGroupLSN != 0
		part.mu.RUnlock()

		if curMeta.State == pebblepool.StateDeleted {
			part.popStagedItemKeysThrough(ent.lsn)
			appliedThrough = ent.lsn
			i++
			continue
		}
		if curMeta.State == pebblepool.StateFrozen && uint64(ent.lastPartSeq) > curMeta.FrozenAtSeq {
			return appliedThrough, ent.lsn, ErrPartFrozen
		}

		pebbleAlreadyApplied := recovering && uint64(ent.lastPartSeq) <= curMeta.AppliedPartitionSeq

		if ent.env.OwnershipEpoch > part.qv2.OwnershipEpoch() {
			if serr := part.qv2.SetOwnershipEpoch(ent.env.OwnershipEpoch); serr != nil {
				return appliedThrough, ent.lsn, serr
			}
		}

		env := ent.env
		env.GroupLSN = partition.GroupLSN(ent.lsn)

		var applyErr error
		if ent.fromPrimaryQueue {
			applied, aerr := part.qv2.ApplyCommittedBySeq(ctx, ent.lastPartSeq, partition.GroupLSN(ent.lsn))
			if aerr != nil {
				applyErr = aerr
			} else if !applied {
				applyErr = part.qv2.ApplyEnvelope(ctx, env)
			}
		} else if pebbleAlreadyApplied && ent.env.OwnershipEpoch < part.qv2.OwnershipEpoch() {
			applyErr = part.qv2.ApplyEnvelopeForRecovery(ctx, env)
		} else {
			applyErr = part.qv2.ApplyEnvelope(ctx, env)
		}
		if applyErr != nil && !isDeterministicQueueLogicalErr(applyErr) {
			return appliedThrough, ent.lsn, g.observeColdErr(applyErr)
		}

		firstLSN := ent.lsn
		lastEnt := ent
		step := 1
		var (
			tailErr     error
			tailFailLSN uint64
		)
		if !ent.fromPrimaryQueue && !recovering && hasBase &&
			curMeta.State == pebblepool.StateActive && curMeta.OwnershipEpoch == uint64(env.OwnershipEpoch) &&
			curMeta.AppliedPartitionSeq+1 == uint64(env.FirstSeq) && queueengine.IsSingleEnqueueEnvelope(env) {
			size := len(lastEnt.env.Payload)
			for step < maxCoalesceEntries && i+step < len(entries) && size < maxCoalesceBytes {
				next := entries[i+step]
				size += len(next.env.Payload)
				if size > maxCoalesceBytes || next.fromPrimaryQueue ||
					next.env.OwnershipEpoch != lastEnt.env.OwnershipEpoch ||
					next.env.FirstSeq != lastEnt.lastPartSeq+1 ||
					next.lastPartSeq != next.env.FirstSeq ||
					!queueengine.IsSingleEnqueueEnvelope(next.env) ||
					g.isStaleDataRecord(next.partID, next.env.OwnershipEpoch, next.lastPartSeq) {
					break
				}
				next.env.GroupLSN = partition.GroupLSN(next.lsn)
				if nerr := part.qv2.ApplyEnvelope(ctx, next.env); nerr != nil && !isDeterministicQueueLogicalErr(nerr) {
					tailErr = g.observeColdErr(nerr)
					tailFailLSN = next.lsn
					break
				}
				lastEnt = next
				step++
			}
		}
		part.coldGCDirty.Store(true)
		if isColdCancelRuleEnvelope(env) {
			part.notePendingColdCancelSeq(uint64(ent.lastPartSeq))
		}

		if !pebbleAlreadyApplied && curMeta.OwnershipEpoch <= uint64(lastEnt.env.OwnershipEpoch) {
			nextMeta := curMeta
			if uint64(lastEnt.env.OwnershipEpoch) > nextMeta.OwnershipEpoch {
				nextMeta.OwnershipEpoch = uint64(lastEnt.env.OwnershipEpoch)
			}
			if uint64(lastEnt.lastPartSeq) > nextMeta.AppliedPartitionSeq {
				nextMeta.AppliedPartitionSeq = uint64(lastEnt.lastPartSeq)
			}
			if lastEnt.lsn > nextMeta.AppliedGroupLSN {
				nextMeta.AppliedGroupLSN = lastEnt.lsn
			}
			// Pass groupLSN=0 so GroupMeta.AppliedGroupLSN stays monotonic behind
			// any sibling partition still running in this parallel window.
			if merr := part.applyPoolDataMeta(nextMeta, 0); merr != nil {
				return appliedThrough, firstLSN, merr
			}
		}

		part.mu.Lock()
		if lastEnt.lastPartSeq > part.appliedPartSeq {
			part.appliedPartSeq = lastEnt.lastPartSeq
		}
		if lastEnt.lastPartSeq > part.committedSeq {
			part.committedSeq = lastEnt.lastPartSeq
		}
		if lastEnt.lastPartSeq > part.qv2SeqFloor {
			part.qv2SeqFloor = lastEnt.lastPartSeq
		}
		if part.recovering && uint64(part.appliedPartSeq) >= curMeta.AppliedPartitionSeq {
			part.recovering = false
		}
		part.lastAppliedGroupLSN = max(part.lastAppliedGroupLSN, lastEnt.lsn)
		if part.minUncheckpointedGroupLSN == 0 || firstLSN < part.minUncheckpointedGroupLSN {
			part.minUncheckpointedGroupLSN = firstLSN
		}
		needBaseCkpt := part.partFS != nil && part.ckptGroupLSN == 0 && firstLSN > 1
		part.mu.Unlock()
		if needBaseCkpt {
			baseLSN := firstLSN - 1
			written, werr := part.writeCkptMeta(baseLSN, 0, 0, true, false)
			if werr != nil {
				return appliedThrough, firstLSN, werr
			}
			if written {
				part.mu.Lock()
				if part.ckptGroupLSN == 0 {
					part.ckptGroupLSN = baseLSN
				}
				part.mu.Unlock()
			}
		}
		part.popStagedItemKeysThrough(lastEnt.lsn)
		appliedThrough = lastEnt.lsn
		if tailErr != nil {
			return appliedThrough, tailFailLSN, tailErr
		}
		i += step
	}
	return appliedThrough, 0, nil
}

func (g *QueueGroup) popApplyHeads(n uint64) {
	g.applyQMu.Lock()
	for ; n > 0 && len(g.applyQueue) != 0; n-- {
		head := g.applyQueue[0]
		g.applyQueueBytes -= int64(head.payloadBytes)
		if g.applyQueueBytes < 0 {
			g.applyQueueBytes = 0
		}
		if head.partID.Valid() && g.pendingApplyByPart != nil {
			if rem := g.pendingApplyByPart[head.partID] - 1; rem <= 0 {
				delete(g.pendingApplyByPart, head.partID)
			} else {
				g.pendingApplyByPart[head.partID] = rem
			}
		}
		g.applyQueue[0] = queueGroupApplyEntry{}
		g.applyQueue = g.applyQueue[1:]
		if len(g.applyQueue) == 0 {
			g.applyQueue = nil
			g.applyQueueBytes = 0
			clear(g.pendingApplyByPart)
		}
	}
	g.applyQMu.Unlock()
}

// isDeterministicQueueLogicalErr reports whether err is a deterministic logical
// rejection (duplicate, invalid lease, canceled, missing, or singleton conflict)
// that must never kill or halt the replica during replicated WAL Apply.
func isDeterministicQueueLogicalErr(err error) bool {
	if err == nil {
		return false
	}
	return errors.Is(err, stqueue.ErrDuplicateItem) ||
		errors.Is(err, stqueue.ErrInvalidLease) ||
		errors.Is(err, stqueue.ErrCanceled) ||
		errors.Is(err, stqueue.ErrNotFound) ||
		errors.Is(err, stqueue.ErrSingletonExists) ||
		errors.Is(err, stqueue.ErrInvalidArg)
}

// applyQueueEntriesToEngine returns the last LSN covered by the index update.
// the queue head pins the WAL until the partition takes over that pin.
func (g *QueueGroup) applyQueueEntriesToEngine(ctx context.Context, ent queueGroupApplyEntry, upTo uint64) (uint64, error) {
	skip := func() (uint64, error) {
		if err := g.setDBGroupAppliedLSN(ent.lsn); err != nil {
			return 0, err
		}
		if p := g.partition(ent.partID); p != nil {
			p.popStagedItemKeysThrough(ent.lsn)
		}
		return ent.lsn, nil
	}
	if g.isStaleDataRecord(ent.partID, ent.env.OwnershipEpoch, ent.lastPartSeq) {
		return skip()
	}
	part := g.partition(ent.partID)
	if part == nil || part.qv2 == nil {
		return skip()
	}

	curMeta := part.poolMeta()
	part.mu.RLock()
	recovering := part.recovering
	hasBase := part.partFS == nil || part.ckptGroupLSN != 0
	part.mu.RUnlock()

	if curMeta.State == pebblepool.StateDeleted {
		return skip()
	}
	if curMeta.State == pebblepool.StateFrozen && uint64(ent.lastPartSeq) > curMeta.FrozenAtSeq {
		return 0, ErrPartFrozen
	}

	pebbleAlreadyApplied := recovering && uint64(ent.lastPartSeq) <= curMeta.AppliedPartitionSeq

	// Ensure queuev2's OwnershipEpoch matches the envelope epoch (monotonic).
	if ent.env.OwnershipEpoch > part.qv2.OwnershipEpoch() {
		if err := part.qv2.SetOwnershipEpoch(ent.env.OwnershipEpoch); err != nil {
			return 0, err
		}
	}

	env := ent.env
	env.GroupLSN = partition.GroupLSN(ent.lsn)

	var applyErr error
	if ent.fromPrimaryQueue {
		applied, err := part.qv2.ApplyCommittedBySeq(ctx, ent.lastPartSeq, partition.GroupLSN(ent.lsn))
		if err != nil {
			applyErr = err
		} else if !applied {
			applyErr = part.qv2.ApplyEnvelope(ctx, env)
		}
	} else if pebbleAlreadyApplied && ent.env.OwnershipEpoch < part.qv2.OwnershipEpoch() {
		applyErr = part.qv2.ApplyEnvelopeForRecovery(ctx, env)
	} else {
		applyErr = part.qv2.ApplyEnvelope(ctx, env)
	}
	if applyErr != nil {
		if !isDeterministicQueueLogicalErr(applyErr) {
			return 0, g.observeColdErr(applyErr)
		}
	}
	firstLSN := ent.lsn
	var tailErr error
	if ent.lsn < upTo && !ent.fromPrimaryQueue && !recovering && hasBase &&
		curMeta.State == pebblepool.StateActive && curMeta.OwnershipEpoch == uint64(env.OwnershipEpoch) &&
		curMeta.AppliedPartitionSeq+1 == uint64(env.FirstSeq) && queueengine.IsSingleEnqueueEnvelope(env) {
		ent, tailErr = g.applyEnqueueTail(ctx, part, ent, upTo)
	}
	part.coldGCDirty.Store(true)
	if isColdCancelRuleEnvelope(env) {
		part.notePendingColdCancelSeq(uint64(ent.lastPartSeq))
	}

	// Advance pebblepool partition metadata monotonically through Apply (enforcing
	// StateFrozen defense-in-depth at pebblepool), skipping redundant Pebble Apply
	// when recovery replays uncheckpointed items already covered by Pebble metadata.
	if !pebbleAlreadyApplied && curMeta.OwnershipEpoch <= uint64(ent.env.OwnershipEpoch) {
		nextMeta := curMeta
		if uint64(ent.env.OwnershipEpoch) > nextMeta.OwnershipEpoch {
			nextMeta.OwnershipEpoch = uint64(ent.env.OwnershipEpoch)
		}
		if uint64(ent.lastPartSeq) > nextMeta.AppliedPartitionSeq {
			nextMeta.AppliedPartitionSeq = uint64(ent.lastPartSeq)
		}
		if ent.lsn > nextMeta.AppliedGroupLSN {
			nextMeta.AppliedGroupLSN = ent.lsn
		}
		if err := part.applyPoolDataMeta(nextMeta, ent.lsn); err != nil {
			return 0, err
		}
	} else {
		if err := g.setDBGroupAppliedLSN(ent.lsn); err != nil {
			return 0, err
		}
	}

	part.mu.Lock()
	if ent.lastPartSeq > part.appliedPartSeq {
		part.appliedPartSeq = ent.lastPartSeq
	}
	if ent.lastPartSeq > part.committedSeq {
		part.committedSeq = ent.lastPartSeq
	}
	if ent.lastPartSeq > part.qv2SeqFloor {
		part.qv2SeqFloor = ent.lastPartSeq
	}
	if part.recovering && uint64(part.appliedPartSeq) >= curMeta.AppliedPartitionSeq {
		part.recovering = false
	}
	// the checkpoint must cover every record before it can drop the first WAL pin.
	part.lastAppliedGroupLSN = max(part.lastAppliedGroupLSN, ent.lsn)
	if part.minUncheckpointedGroupLSN == 0 || firstLSN < part.minUncheckpointedGroupLSN {
		part.minUncheckpointedGroupLSN = firstLSN
	}
	needBaseCkpt := part.partFS != nil && part.ckptGroupLSN == 0 && firstLSN > 1
	part.mu.Unlock()
	if needBaseCkpt {
		baseLSN := firstLSN - 1
		written, err := part.writeCkptMeta(baseLSN, 0, 0, true, false)
		if err != nil {
			return 0, err
		}
		if written {
			part.mu.Lock()
			if part.ckptGroupLSN == 0 {
				part.ckptGroupLSN = baseLSN
			}
			part.mu.Unlock()
		}
	}
	part.popStagedItemKeysThrough(ent.lsn)
	return ent.lsn, tailErr
}

// applyEnqueueTail applies each envelope at its own WAL position.  only
// the index update is shared.  a failed envelope stays at the head for retry.
func (g *QueueGroup) applyEnqueueTail(ctx context.Context, part *queueGroupPartition, last queueGroupApplyEntry, upTo uint64) (queueGroupApplyEntry, error) {
	const maxEntries = 64
	const maxBytes = 1 << 20
	size := len(last.env.Payload)
	for i := 1; i < maxEntries && last.lsn < upTo && size < maxBytes; i++ {
		g.applyQMu.Lock()
		if i >= len(g.applyQueue) {
			g.applyQMu.Unlock()
			break
		}
		next := g.applyQueue[i]
		g.applyQMu.Unlock()
		size += len(next.env.Payload)
		if size > maxBytes || next.kind != qApplyKindQueue || next.skip || next.fromPrimaryQueue ||
			next.partID != part.partID || next.env.OwnershipEpoch != last.env.OwnershipEpoch ||
			next.lsn != last.lsn+1 || next.env.FirstSeq != last.lastPartSeq+1 ||
			next.lastPartSeq != next.env.FirstSeq || !queueengine.IsSingleEnqueueEnvelope(next.env) ||
			g.isStaleDataRecord(next.partID, next.env.OwnershipEpoch, next.lastPartSeq) {
			break
		}
		next.env.GroupLSN = partition.GroupLSN(next.lsn)
		if err := part.qv2.ApplyEnvelope(ctx, next.env); err != nil && !isDeterministicQueueLogicalErr(err) {
			return last, g.observeColdErr(err)
		}
		last = next
	}
	return last, nil
}

func (s *queueGroupStaging) Truncate(lsn uint64) {
	g := s.group
	g.applyQMu.Lock()
	kept := g.applyQueue[:0]
	var keptBytes int64
	var pendingFreeze map[partition.PartitionID]bool
	clear(g.pendingApplyByPart)
	for _, ent := range g.applyQueue {
		if ent.lsn <= lsn {
			kept = append(kept, ent)
			keptBytes += int64(ent.payloadBytes)
			if ent.partID.Valid() {
				if g.pendingApplyByPart == nil {
					g.pendingApplyByPart = make(map[partition.PartitionID]int)
				}
				g.pendingApplyByPart[ent.partID]++
			}
			if ent.kind == qApplyKindControl && !ent.skip && ent.ctrl.op == qPartOpFreeze {
				if pendingFreeze == nil {
					pendingFreeze = make(map[partition.PartitionID]bool)
				}
				pendingFreeze[ent.partID] = true
			}
		}
	}
	if len(kept) == 0 {
		g.applyQueue = nil
		g.applyQueueBytes = 0
	} else {
		clear(g.applyQueue[len(kept):])
		g.applyQueue = kept
		g.applyQueueBytes = keptBytes
	}
	if g.lastStagedLSN > lsn {
		g.lastStagedLSN = max(lsn, g.appliedGroupLSN.Load())
	}
	g.applyQMu.Unlock()

	for {
		c := g.committedLSN.Load()
		if c <= lsn || g.committedLSN.CompareAndSwap(c, lsn) {
			break
		}
	}

	for _, p := range g.sortedPartitionsSnapshot() {
		var qv2Floor partition.PartitionSeq
		if p.qv2 != nil {
			p.qv2.TruncateUncommitted()
			qv2Floor = max(p.qv2.CommittedSeq(), p.qv2.AppliedSeq())
		}
		p.outboxMu.Lock()
		if p.outboxStaging != nil {
			p.outboxStaging.TruncateFrom(lsn + 1)
		}
		p.outboxMu.Unlock()
		p.truncateStagedItemKeysAfter(lsn)

		seqAtLSN := g.partSeqAtLSN(p, lsn)
		p.mu.Lock()
		p.lastStagedPartSeq = seqAtLSN
		if p.committedSeq > seqAtLSN {
			p.committedSeq = seqAtLSN
		}
		p.qv2SeqFloor = qv2Floor
		clearedFreeze := false
		if p.freezeFencing && !p.frozen && !p.freezeInProgress && !p.reclaimed && !pendingFreeze[p.partID] {
			p.freezeFencing = false
			p.stateGen.Add(1)
			clearedFreeze = true
		}
		p.mu.Unlock()
		if clearedFreeze {
			g.refreshPriorityParts()
		}
	}
	g.notifyApplied()
}

// Reset implements shard.StagingResetter, clearing all staged overlay state
// and resetting group staging watermarks to baseLSN after snapshot install or
// demotion rebuild.
func (s *queueGroupStaging) Reset(baseLSN uint64) {
	g := s.group
	for _, p := range g.sortedPartitionsSnapshot() {
		p.clearClaimReplay()
	}
	g.applyQMu.Lock()
	g.applyQueue = nil
	g.applyQueueBytes = 0
	clear(g.pendingApplyByPart)
	g.lastStagedLSN = baseLSN
	g.applyQMu.Unlock()

	g.committedLSN.Store(baseLSN)
	g.persistedCommitLSN.Store(baseLSN)

	for _, p := range g.sortedPartitionsSnapshot() {
		var qv2Floor partition.PartitionSeq
		if p.qv2 != nil {
			p.qv2.TruncateUncommitted()
			qv2Floor = max(p.qv2.CommittedSeq(), p.qv2.AppliedSeq())
		}
		p.outboxMu.Lock()
		if p.outboxStaging != nil {
			p.outboxStaging.DiscardAll()
		}
		p.outboxMu.Unlock()
		p.clearStagedItemKeys()

		p.mu.Lock()
		p.lastStagedPartSeq = max(p.appliedPartSeq, qv2Floor)
		if p.committedSeq > p.lastStagedPartSeq {
			p.committedSeq = p.lastStagedPartSeq
		}
		p.qv2SeqFloor = qv2Floor
		clearedFreeze := false
		if p.freezeFencing && !p.frozen && !p.freezeInProgress && !p.reclaimed {
			p.freezeFencing = false
			p.stateGen.Add(1)
			clearedFreeze = true
		}
		p.mu.Unlock()
		if clearedFreeze {
			g.refreshPriorityParts()
		}
	}
	g.notifyApplied()
}

var _ shard.StagingResetter = (*queueGroupStaging)(nil)

func (s *queueGroupStaging) Bytes() int64 { return s.group.OverlayBytes() }

// -----------------------------------------------------------------------------
// Checkpoint sidecar helpers & error mapping
// -----------------------------------------------------------------------------

func sweepOrphanQGroupCkptTmps(fs sys.FileStore) {
	if fs == nil {
		return
	}
	names, err := fs.List()
	if err != nil {
		return
	}
	removedAny := false
	for _, name := range names {
		if strings.HasPrefix(name, "qgroup_ckpt.") && strings.HasSuffix(name, ".tmp") {
			if fs.Remove(name) == nil {
				removedAny = true
			}
		}
	}
	if removedAny {
		_ = fs.SyncDir()
	}
}

func (p *queueGroupPartition) writeCkptMeta(
	ckptGroupLSN uint64,
	ckptPartSeq partition.PartitionSeq,
	coldLogDigest uint64,
	onlyIfMissing bool,
	force bool,
) (bool, error) {
	if p == nil || p.partFS == nil {
		return false, nil
	}
	p.ckptFileMu.Lock()
	defer p.ckptFileMu.Unlock()
	if p.retired.Load() {
		return false, nil
	}
	if onlyIfMissing {
		if p.lastWrittenCkptLSN > 0 || p.ckptMetaExists {
			return false, nil
		}
		if _, _, _, hasMeta, _ := readQGroupCkptMeta(p.partFS); hasMeta {
			p.ckptMetaExists = true
			return false, nil
		}
	}
	if !force {
		if ckptGroupLSN < p.lastWrittenCkptLSN {
			return false, nil
		}
		if ckptGroupLSN == p.lastWrittenCkptLSN && ckptPartSeq < p.lastWrittenCkptSeq {
			return false, nil
		}
	}
	if err := writeQGroupCkptMeta(p.partFS, ckptGroupLSN, ckptPartSeq, coldLogDigest); err != nil {
		return false, err
	}
	p.ckptMetaExists = true
	if force || ckptGroupLSN > p.lastWrittenCkptLSN {
		p.lastWrittenCkptLSN = ckptGroupLSN
		p.lastWrittenCkptSeq = ckptPartSeq
	} else if ckptGroupLSN == p.lastWrittenCkptLSN && ckptPartSeq > p.lastWrittenCkptSeq {
		p.lastWrittenCkptSeq = ckptPartSeq
	}
	return true, nil
}

// raiseCkptMeta writes lsn to each qgroup_ckpt.bin that contains a lower LSN.  the
// caller makes sure that each record through lsn is in a checkpoint and in pebble.
func raiseCkptMeta(parts []*queueGroupPartition, lsn uint64) error {
	for _, p := range parts {
		p.ckptFileMu.Lock()
		behind := p.lastWrittenCkptLSN < lsn
		p.ckptFileMu.Unlock()
		if !behind || p.retired.Load() {
			continue
		}
		p.mu.RLock()
		clDigest := p.coldLogDigest
		p.mu.RUnlock()
		if _, err := p.writeCkptMeta(lsn, p.durableCheckpointSeq(), clDigest, false, false); err != nil && !p.retired.Load() {
			return err
		}
	}
	return nil
}

func writeQGroupCkptMeta(fs sys.FileStore, ckptGroupLSN uint64, ckptPartSeq partition.PartitionSeq, coldLogDigest uint64) error {
	if fs == nil {
		return nil
	}
	var buf [qGroupCkptMetaSize]byte
	binary.BigEndian.PutUint32(buf[0:4], qGroupCkptMetaMagic)
	binary.BigEndian.PutUint64(buf[4:12], ckptGroupLSN)
	binary.BigEndian.PutUint64(buf[12:20], uint64(ckptPartSeq))
	binary.BigEndian.PutUint64(buf[20:28], coldLogDigest)
	crc := crc32.Checksum(buf[0:28], kvSnapCRC32Table)
	binary.BigEndian.PutUint32(buf[28:32], crc)

	tmpName := fmt.Sprintf("qgroup_ckpt.%d.tmp", qGroupCkptTmpSeq.Add(1))
	f, err := fs.Open(tmpName)
	if err != nil {
		return err
	}
	if err := f.Truncate(0); err != nil {
		_ = f.Close()
		_ = fs.Remove(tmpName)
		return err
	}
	if _, err := f.Pwrite(buf[:], 0); err != nil {
		_ = f.Close()
		_ = fs.Remove(tmpName)
		return err
	}
	if err := f.Fdatasync(); err != nil {
		_ = f.Close()
		_ = fs.Remove(tmpName)
		return err
	}
	if err := f.Close(); err != nil {
		_ = fs.Remove(tmpName)
		return err
	}
	if err := fs.Rename(tmpName, qGroupCkptMetaFileName); err != nil {
		_ = fs.Remove(tmpName)
		return err
	}
	return fs.SyncDir()
}

func readQGroupCkptMeta(fs sys.FileStore) (uint64, partition.PartitionSeq, uint64, bool, error) {
	if fs == nil {
		return 0, 0, 0, false, nil
	}
	names, err := fs.List()
	if err != nil {
		return 0, 0, 0, false, err
	}
	if !slices.Contains(names, qGroupCkptMetaFileName) {
		return 0, 0, 0, false, nil
	}
	f, err := fs.Open(qGroupCkptMetaFileName)
	if err != nil {
		if errors.Is(err, os.ErrNotExist) {
			return 0, 0, 0, false, nil
		}
		return 0, 0, 0, false, err
	}
	defer func() { _ = f.Close() }()
	var buf [qGroupCkptMetaSize]byte
	n, err := f.Pread(buf[:], 0)
	if err != nil && !errors.Is(err, io.EOF) {
		return 0, 0, 0, false, err
	}
	if n < qGroupCkptMetaHeaderSize {
		return 0, 0, 0, false, nil
	}
	if binary.BigEndian.Uint32(buf[0:4]) != qGroupCkptMetaMagic {
		return 0, 0, 0, false, nil
	}
	wantCRC := binary.BigEndian.Uint32(buf[28:32])
	if crc32.Checksum(buf[0:28], kvSnapCRC32Table) != wantCRC {
		return 0, 0, 0, false, nil
	}
	return binary.BigEndian.Uint64(buf[4:12]),
		partition.PartitionSeq(binary.BigEndian.Uint64(buf[12:20])),
		binary.BigEndian.Uint64(buf[20:28]),
		true, nil
}

func mapQueueGroupErr(err error) error {
	if err == nil {
		return nil
	}
	if errors.Is(err, shard.ErrMutationOutcomeUnknown) || errors.Is(err, engine.ErrMutationOutcomeUnknown) || errors.Is(err, stqueue.ErrMutationOutcomeUnknown) {
		return mapKVShardErr(err)
	}
	if errors.Is(err, shard.ErrClosed) || errors.Is(err, engine.ErrEngineClosed) || errors.Is(err, stqueue.ErrClosed) || errors.Is(err, coldlog.ErrClosed) {
		if !errors.Is(err, stqueue.ErrClosed) {
			err = fmt.Errorf("%w: %w", stqueue.ErrClosed, err)
		}
		if !errors.Is(err, engine.ErrEngineClosed) {
			err = fmt.Errorf("%w: %w", engine.ErrEngineClosed, err)
		}
		return err
	}
	if oe, ok := shard.IsOverload(err); ok && oe.Reason == shard.OverloadOverlayBudget {
		if errors.Is(err, stqueue.ErrOverlayFull) {
			return err
		}
		return fmt.Errorf("%w: %w", stqueue.ErrOverlayFull, err)
	}
	if errors.Is(err, stqueue.ErrOverlayFull) {
		return &shard.OverloadError{Reason: shard.OverloadOverlayBudget, Err: err}
	}
	if errors.Is(err, coldlog.ErrNeedsCatchup) {
		return fmt.Errorf("%w: %w", ErrNeedCatchup, err)
	}
	return mapKVShardErr(err)
}
