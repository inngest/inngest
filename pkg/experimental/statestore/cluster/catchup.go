package cluster

import (
	"context"
	"errors"
	"fmt"
	"io"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/cespare/xxhash/v2"
	"github.com/inngest/inngest/pkg/experimental/statestore/coldlog"
	"github.com/inngest/inngest/pkg/experimental/statestore/internal/installmarker"
	"github.com/inngest/inngest/pkg/experimental/statestore/internal/storemetrics"
	"github.com/inngest/inngest/pkg/experimental/statestore/partition"
	stqueue "github.com/inngest/inngest/pkg/experimental/statestore/queue"
	"github.com/inngest/inngest/pkg/experimental/statestore/record/engine"
	"github.com/inngest/inngest/pkg/experimental/statestore/shard"
	"github.com/inngest/inngest/pkg/experimental/statestore/sim"
	"github.com/inngest/inngest/pkg/experimental/statestore/sys"
	"github.com/inngest/inngest/pkg/experimental/statestore/wal"
	"github.com/inngest/inngest/pkg/telemetry/metrics"
)

const (
	defaultCatchupConcurrency     = 4
	defaultCatchupLiveBufSize     = 16384
	defaultCatchupStallTimeout    = 30 * time.Second
	defaultFullSnapshotHoldWindow = 3 * defaultNodeReportInterval
	maxCatchupWaitCommittedWindow = 5 * time.Second
	defaultCatchupLiveBatchMax    = 2048
	catchupLiveBatchHeaderBytes   = 64
	maxCatchupLiveBatchBytes      = 32 << 20
	maxCatchupChunkBytes          = 4 << 20
	// Keep delta responses strictly below tcp.MaxBulkFrameBytes (40 MiB) so a
	// single CatchupStartRespMsg frame never trips tcp.ErrFrameTooLarge.
	maxCatchupInlineDeltaBytes = 36 << 20
	// a small delta can span many batches from other shards.  reclaim
	// stops at the first pinned segment until the scan ends.
	minCatchupDeltaSegments         = 32
	maxCatchupDeltaSegments         = 192
	minCatchupDeltaScanBytes        = 2 << 30
	maxCatchupDeltaScanBytes        = 12 << 30
	catchupReplayMaxBatchRecords    = 1024
	catchupReplayDefaultMaxBytes    = 8 << 20
	catchupReplayMaxBytesCap        = 16 << 20
	catchupReplayRecordOverhead     = 256
	catchupPreCloseConvergedRecords = 32
	// the primary paces the writes of the shard after 3 replay passes of the
	// follower that do not make the gap smaller, or after 16 passes or one
	// CatchupStallTimeout without a close.  a close with a large gap misses
	// records that the tail no longer has.
	catchupLiveReplayPaceAfterNoShrink = 3
	catchupLiveReplayUnpacedPassBudget = 16
	// catchupLivePaceAfterHighBatches requires 3 consecutive slow live batches
	// that leave the live subscriber buffer at >= 50% occupancy before enabling
	// write pacing, avoiding false pacing on transient bursts or fast links.
	catchupLivePaceAfterHighBatches = 3
	catchupPacingBudgetStalls       = 8
	maxCatchupPacingBudget          = time.Minute
	// catchupGapCheckLen is the CatchupChunkReqMsg.Length of a gap check
	// at the end of a replay pass.  a request with no Filename and Length 0
	// is a keepalive.  the primary refuses every other negative Length.
	catchupGapCheckLen   = -1
	catchupClosingReason = "catchup receiver closing"

	maxRecentCatchupFailures = 32
	maxCatchupOverflowRounds = 8

	catchupRolePrimary  = "primary"
	catchupRoleFollower = "follower"

	catchupFailStartRPC      = "start_rpc"
	catchupFailStartRejected = "start_rejected"
	catchupFailStallTimeout  = "stall_timeout"
	catchupFailTailOverflow  = "tail_overflow"
	catchupFailPacingBudget  = "pacing_budget"
	catchupFailLiveStream    = "live_stream"
	catchupFailChunkCopy     = "chunk_copy"
	catchupFailInstall       = "install"
	catchupFailReplay        = "replay"
	catchupFailDoneRPC       = "done_rpc"
	catchupFailAborted       = "aborted"
	catchupFailCanceled      = "canceled"
	catchupFailOther         = "other"
)

type catchupWarnState struct {
	startReject *storemetrics.WarnLimiter
	doneReject  *storemetrics.WarnLimiter
	liveAbort   *storemetrics.WarnLimiter
	watchdog    *storemetrics.WarnLimiter
	overflow    *storemetrics.WarnLimiter
}

var catchupWarnStates sync.Map // map[*Replica]*catchupWarnState

// ErrFullSnapshotLimit is returned (retryably) by HandleCatchupStart when a
// follower that still holds local shard data requests a full snapshot while
// another full snapshot is already running on the shard or another replica in
// the shard's table reports having no local data (A2 wipe admission limit).
var ErrFullSnapshotLimit = errors.New("cluster: full snapshot admission limited")

// FullSnapshotBlockInfo describes why a primary replica is currently refusing
// full snapshots for data-bearing followers under the A2 wipe admission limit.
type FullSnapshotBlockInfo struct {
	Reason    string `json:"reason"`
	BlockedBy string `json:"blocked_by,omitempty"`
	SinceMS   int64  `json:"since_ms,omitempty"`
}

type fullSnapshotBlockError struct {
	info FullSnapshotBlockInfo
}

func (e *fullSnapshotBlockError) Error() string {
	return fmt.Sprintf("%s: reason=%s blocked_by=%s since_ms=%d",
		ErrFullSnapshotLimit.Error(), e.info.Reason, e.info.BlockedBy, e.info.SinceMS)
}

func (e *fullSnapshotBlockError) Unwrap() error {
	return ErrFullSnapshotLimit
}

type emptyPeerTracked struct {
	nodeID        string
	reportAge     time.Duration
	sinceMS       int64
	firstSeenMono time.Duration
}

// catchupWipeLimitState holds per-Replica A2 wipe-limit state. All non-atomic
// fields are protected by Replica.catchupMu so no new mutex is introduced.
type catchupWipeLimitState struct {
	localDataWiped atomic.Bool

	seenTerm       uint64
	reportSeenTerm uint64
	hasReportReply bool
	lastReplyMono  time.Duration
	emptyPeers     []emptyPeerTracked

	holdUntilMono time.Duration
	holdReason    string
	holdBy        string
	holdSinceMS   int64
}

var catchupWipeLimitStates sync.Map // map[*Replica]*catchupWipeLimitState

func (r *Replica) wipeLimitState() *catchupWipeLimitState {
	if v, ok := catchupWipeLimitStates.Load(r); ok {
		return v.(*catchupWipeLimitState)
	}
	st := &catchupWipeLimitState{}
	actual, loaded := catchupWipeLimitStates.LoadOrStore(r, st)
	if !loaded && r.stopCtx != nil {
		context.AfterFunc(r.stopCtx, func() {
			catchupWipeLimitStates.Delete(r)
		})
	}
	return actual.(*catchupWipeLimitState)
}

func (r *Replica) setLocalDataWiped(wiped bool) bool {
	if r == nil {
		return false
	}
	prev := r.wipeLimitState().localDataWiped.Swap(wiped)
	if wiped != prev && r.cfg.WakeReport != nil {
		r.cfg.WakeReport()
	}
	return prev
}

// wipeFailedBeforeDestruction reports whether a failed WipeForInstall call is
// proven to have returned before writing wipe.started or destroying local data.
func (r *Replica) wipeFailedBeforeDestruction(err error, hadKept bool, beforeStageGen uint64) bool {
	rt := r.storeRuntime()
	if rt == nil {
		return false
	}
	if rt.Installing() || rt.StageGen() != beforeStageGen {
		return false
	}
	if hadKept {
		// beginWipe clears KeptData immediately upon writing (or indeterminately
		// writing) wipe.started; non-nil KeptData proves wipe never started.
		return rt.KeptData() != nil
	}
	if errors.Is(err, shard.ErrInstallMarkerIndeterminate) || errors.Is(err, installmarker.ErrIndeterminate) {
		return false
	}
	started, checkErr := rt.HasWipeStarted()
	if checkErr != nil || started {
		return false
	}
	return true
}

// HasLocalData reports whether this replica currently holds local shard data of
// its own (not freshly empty and not wiped/installing a snapshot).
func (r *Replica) HasLocalData() bool {
	if r == nil {
		return false
	}
	if r.wipeLimitState().localDataWiped.Load() {
		return false
	}
	if r.runtimeStore != nil {
		if rt := r.runtimeStore.Runtime(); rt != nil {
			if rt.Wiping() || rt.Installing() {
				return false
			}
			// A kept-data replica holds its intact local files until a full
			// snapshot install begins wiping them; report HasLocalData=true so
			// the primary's A2 wipe-admission guard serializes wipes across
			// kept-data followers instead of letting two wipe simultaneously.
			if rt.KeptData() != nil {
				return true
			}
		}
	}
	if r.store == nil {
		return false
	}
	if r.store.AppliedLSN() > 0 || r.store.CommittedLSN() > 0 {
		return true
	}
	if r.cfg.WALCoord != nil && r.cfg.WALCoord.WAL() != nil {
		w := r.cfg.WALCoord.WAL()
		st, _ := w.ShardState(r.shardID)
		if st.DurableLSN > 0 || st.PrefixHash != 0 || w.ShardStagedLSN(r.shardID) > 0 {
			return true
		}
	}
	_, dur, staged, hash := r.store.WALState()
	return dur > 0 || staged > 0 || hash != 0
}

func (r *Replica) fullSnapshotHoldDuration() time.Duration {
	return min(defaultFullSnapshotHoldWindow, r.catchupRPCTimeout())
}

// OnEmptyPeerReport delivers the coordinator's latest per-shard summary of
// empty table peers from ReportReply to this primary replica.
func (r *Replica) OnEmptyPeerReport(term uint64, reqStartMono time.Duration, peers []EmptyPeerShardInfo) {
	if r == nil || term == 0 {
		return
	}
	nowMS := r.cfg.Clock.NowMS()
	r.catchupMu.Lock()
	defer r.catchupMu.Unlock()

	st := r.wipeLimitState()
	if term < st.reportSeenTerm {
		return
	}
	if term == st.reportSeenTerm && st.hasReportReply && reqStartMono < st.lastReplyMono {
		return
	}

	prevByNode := make(map[string]emptyPeerTracked, len(st.emptyPeers))
	for _, p := range st.emptyPeers {
		prevByNode[p.nodeID] = p
	}
	prevReplyMono := st.lastReplyMono
	hadPrevReply := st.hasReportReply
	stallTimeout := r.catchupRPCTimeout()

	st.reportSeenTerm = term
	st.hasReportReply = true
	st.lastReplyMono = reqStartMono
	if term > st.seenTerm {
		st.seenTerm = term
	}
	if st.holdReason == "awaiting_peer_report" {
		st.holdUntilMono = 0
		st.holdReason = ""
		st.holdBy = ""
		st.holdSinceMS = 0
	}

	if len(peers) == 0 {
		st.emptyPeers = nil
		return
	}
	tracked := make([]emptyPeerTracked, 0, len(peers))
	for _, p := range peers {
		if p.NodeID == "" || p.NodeID == r.nodeID {
			continue
		}
		hasActiveSession := false
		for _, active := range r.catchupSessions {
			if active.followerID == p.NodeID {
				hasActiveSession = true
				break
			}
		}
		reportAge := max(p.ReportAge, 0)
		// Anchor firstSeenMono to the peer's report instant and keep that
		// anchor across consecutive heartbeats while the peer stays empty
		// without an active catchup session, so a live peer that cannot mount
		// or reach the primary expires after stallTimeout instead of blocking
		// healthy followers forever. Reset the anchor when the peer has an
		// active catchup session or resumes reporting after going silent past
		// stallTimeout.
		firstSeenMono := reqStartMono - reportAge
		var sinceMS int64
		if hasActiveSession {
			firstSeenMono = reqStartMono
		}
		if prev, hadPrev := prevByNode[p.NodeID]; hadPrev {
			wasSilent := hadPrevReply && prev.reportAge+max(reqStartMono-prevReplyMono, 0) >= stallTimeout
			if !wasSilent && !hasActiveSession {
				firstSeenMono = prev.firstSeenMono
				sinceMS = prev.sinceMS
			} else if hasActiveSession {
				sinceMS = prev.sinceMS
			}
		}
		if sinceMS == 0 {
			if p.LastReportMS > 0 {
				sinceMS = p.LastReportMS
			} else {
				sinceMS = nowMS
			}
		}
		tracked = append(tracked, emptyPeerTracked{
			nodeID:        p.NodeID,
			reportAge:     reportAge,
			sinceMS:       sinceMS,
			firstSeenMono: firstSeenMono,
		})
	}
	st.emptyPeers = tracked
}

// ArmFullSnapshotPreReportHold explicitly arms the pre-first-reply full
// snapshot hold window for the current primary term until either a fresh
// OnEmptyPeerReport arrives or the hold window elapses.
func (r *Replica) ArmFullSnapshotPreReportHold() {
	if r == nil {
		return
	}
	ps := r.primarySnap.Load()
	var term uint64
	if ps != nil {
		term = ps.term
	}
	nowMono := r.cfg.Clock.MonoNow()
	nowMS := r.cfg.Clock.NowMS()
	r.catchupMu.Lock()
	st := r.wipeLimitState()
	st.seenTerm = term
	if st.reportSeenTerm >= term {
		st.reportSeenTerm = 0
		st.hasReportReply = false
	}
	st.holdUntilMono = nowMono + r.fullSnapshotHoldDuration()
	st.holdReason = "awaiting_peer_report"
	st.holdBy = "coordinator"
	st.holdSinceMS = nowMS
	r.catchupMu.Unlock()
}

// FullSnapshotBlockInfo returns the active A2 full-snapshot admission blocker
// on this primary replica (if any) for operational observability (/debug/shards).
func (r *Replica) FullSnapshotBlockInfo() *FullSnapshotBlockInfo {
	if r == nil {
		return nil
	}
	ps := r.primarySnap.Load()
	if ps == nil || ps.mode != ModePrimary {
		return nil
	}
	r.catchupMu.Lock()
	block, blocked, _ := r.checkFullSnapshotAdmissionLocked("", ps.term, ps, false)
	r.catchupMu.Unlock()
	if !blocked {
		return nil
	}
	return &block
}

func (r *Replica) armFullSnapshotPostAbortHoldLocked(followerID string) {
	if followerID == "" {
		return
	}
	nowMono := r.cfg.Clock.MonoNow()
	until := nowMono + r.fullSnapshotHoldDuration()
	st := r.wipeLimitState()
	if until > st.holdUntilMono {
		st.holdUntilMono = until
	}
	st.holdReason = "recent_full_snapshot_abort"
	st.holdBy = followerID
	st.holdSinceMS = r.cfg.Clock.NowMS()
}

func (r *Replica) hasOtherTablePeer(ps *replicaPrimarySnap, excludeFollowerID string) bool {
	if ps == nil || len(ps.replicas) == 0 {
		return false
	}
	for _, id := range ps.replicas {
		if id != r.nodeID && (excludeFollowerID == "" || id != excludeFollowerID) {
			return true
		}
	}
	return false
}

// checkFullSnapshotAdmissionLocked evaluates the A2 wipe admission rule for a
// data-bearing follower requesting a full snapshot. The caller holds r.catchupMu.
func (r *Replica) checkFullSnapshotAdmissionLocked(
	excludeFollowerID string,
	curTerm uint64,
	ps *replicaPrimarySnap,
	armPreReport bool,
) (block FullSnapshotBlockInfo, blocked bool, shouldWakeReport bool) {
	nowMono := r.cfg.Clock.MonoNow()
	st := r.wipeLimitState()

	// 1. Another active full snapshot session on this shard.
	var bestActive *primaryCatchupSession
	for _, active := range r.catchupSessions {
		if !active.fullSession {
			continue
		}
		if excludeFollowerID != "" && active.followerID == excludeFollowerID {
			continue
		}
		if bestActive == nil || active.startOrder < bestActive.startOrder {
			bestActive = active
		}
	}
	if bestActive != nil {
		by := bestActive.followerID
		if by == "" {
			by = fmt.Sprintf("session:%d", bestActive.sessionID)
		}
		return FullSnapshotBlockInfo{
			Reason:    "active_full_snapshot",
			BlockedBy: by,
			SinceMS:   bestActive.fullStartedAtMS,
		}, true, false
	}

	// 2. Another replica in the shard's table reports no local data, unless it
	//    has left the table or exceeded CatchupStallTimeout without a report.
	stallTimeout := r.catchupRPCTimeout()
	if st.hasReportReply && len(st.emptyPeers) > 0 {
		elapsed := max(nowMono-st.lastReplyMono, 0)
		for _, peer := range st.emptyPeers {
			if peer.nodeID == "" || peer.nodeID == r.nodeID {
				continue
			}
			if excludeFollowerID != "" && peer.nodeID == excludeFollowerID {
				continue
			}
			if ps != nil && len(ps.replicas) > 0 && !slices.Contains(ps.replicas, peer.nodeID) {
				continue
			}
			if peer.reportAge+elapsed >= stallTimeout {
				continue
			}
			if nowMono-peer.firstSeenMono >= stallTimeout {
				continue
			}
			return FullSnapshotBlockInfo{
				Reason:    "empty_peer",
				BlockedBy: peer.nodeID,
				SinceMS:   peer.sinceMS,
			}, true, false
		}
	}

	// 3. Pre-first-reply window on a newly promoted (or same-term restored)
	//    Node-managed primary when another peer exists in the table whose empty
	//    state is not yet known. Never overwrite an active post-abort hold so an
	//    early stale ReportReply cannot clear recent_full_snapshot_abort.
	postAbortActive := st.holdReason == "recent_full_snapshot_abort" && nowMono < st.holdUntilMono
	if armPreReport && curTerm > 0 && !postAbortActive && st.seenTerm != curTerm {
		st.seenTerm = curTerm
		if st.reportSeenTerm < curTerm && r.cfg.Coordinator != nil && r.cfg.WakeReport != nil && r.hasOtherTablePeer(ps, excludeFollowerID) {
			st.holdUntilMono = nowMono + r.fullSnapshotHoldDuration()
			st.holdReason = "awaiting_peer_report"
			st.holdBy = "coordinator"
			st.holdSinceMS = r.cfg.Clock.NowMS()
		}
	}

	// 4. Short single-timestamp hold window (post-aborted full snapshot or
	//    pre-first-reply window on a new primary).
	if st.holdReason != "" && nowMono < st.holdUntilMono {
		switch st.holdReason {
		case "recent_full_snapshot_abort":
			if excludeFollowerID != "" && st.holdBy == excludeFollowerID {
				return FullSnapshotBlockInfo{}, false, false
			}
			if st.holdBy != "" && ps != nil && len(ps.replicas) > 0 && !slices.Contains(ps.replicas, st.holdBy) {
				return FullSnapshotBlockInfo{}, false, false
			}
			wake := st.reportSeenTerm < curTerm && r.cfg.Coordinator != nil && r.cfg.WakeReport != nil
			return FullSnapshotBlockInfo{
				Reason:    st.holdReason,
				BlockedBy: st.holdBy,
				SinceMS:   st.holdSinceMS,
			}, true, wake
		case "awaiting_peer_report":
			if st.reportSeenTerm < curTerm && (ps == nil || len(ps.replicas) == 0 || r.hasOtherTablePeer(ps, excludeFollowerID)) {
				return FullSnapshotBlockInfo{
					Reason:    st.holdReason,
					BlockedBy: st.holdBy,
					SinceMS:   st.holdSinceMS,
				}, true, true
			}
		}
	}

	return FullSnapshotBlockInfo{}, false, false
}

// promoteSessionToFull enforces the A2 full-snapshot admission limit when a
// delta catchup attempt falls back to a full snapshot (replacing setDeltaMode(false)).
func (r *Replica) promoteSessionToFull(sess *primaryCatchupSession) error {
	var wakeReport bool
	defer func() {
		if wakeReport && r.cfg.WakeReport != nil {
			r.cfg.WakeReport()
		}
	}()

	r.catchupMu.Lock()
	defer r.catchupMu.Unlock()
	if r.catchupSessions[sess.sessionID] != sess {
		return ErrCatchupAborted
	}
	if sess.hasLocalData {
		block, blocked, wake := r.checkFullSnapshotAdmissionLocked(sess.followerID, sess.term, r.primarySnap.Load(), true)
		if blocked {
			wakeReport = wake
			return &fullSnapshotBlockError{info: block}
		}
	}
	sess.fullSession = true
	sess.fullStartedAtMS = r.cfg.Clock.NowMS()
	sess.setDeltaMode(false)
	return nil
}

func (r *Replica) catchupWarns() *catchupWarnState {
	if v, ok := catchupWarnStates.Load(r); ok {
		return v.(*catchupWarnState)
	}
	st := &catchupWarnState{
		startReject: storemetrics.NewWarnLimiter(5 * time.Second),
		doneReject:  storemetrics.NewWarnLimiter(5 * time.Second),
		liveAbort:   storemetrics.NewWarnLimiter(5 * time.Second),
		watchdog:    storemetrics.NewWarnLimiter(5 * time.Second),
		overflow:    storemetrics.NewWarnLimiter(5 * time.Second),
	}
	actual, loaded := catchupWarnStates.LoadOrStore(r, st)
	if !loaded && r.stopCtx != nil {
		context.AfterFunc(r.stopCtx, func() {
			catchupWarnStates.Delete(r)
		})
	}
	return actual.(*catchupWarnState)
}

func (r *Replica) catchupRPCTimeout() time.Duration {
	if r.cfg.CatchupStallTimeout > 0 {
		return r.cfg.CatchupStallTimeout
	}
	return defaultCatchupStallTimeout
}

func clockTimeoutErr(callCtx, parentCtx context.Context, err error) error {
	if err != nil && errors.Is(context.Cause(callCtx), context.DeadlineExceeded) && parentCtx.Err() == nil {
		return context.DeadlineExceeded
	}
	return err
}

func (r *Replica) recordCatchupFailure(delta bool, role, reason string) {
	kind := catchupKindNames[catchupKindFull]
	if delta {
		kind = catchupKindNames[catchupKindDelta]
	}
	metrics.IncrStatestoreCatchupFailuresCounter(context.Background(), 1, metrics.CounterOpt{
		PkgName: storemetrics.PkgName,
		Tags: map[string]any{
			"shard_kind": shardKindNames[shardKindIndex(r.kind)],
			"kind":       kind,
			"role":       role,
			"reason":     reason,
		},
	})
}

func classifyCatchupStartErr(err error) string {
	switch {
	case isCatchupLiveOverflowErr(err):
		return catchupFailTailOverflow
	case errors.Is(err, ErrCatchupStalled), errors.Is(err, context.DeadlineExceeded):
		return catchupFailStallTimeout
	case errors.Is(err, context.Canceled):
		return catchupFailCanceled
	default:
		return catchupFailStartRejected
	}
}

type primaryCatchupSession struct {
	startOrder           uint64
	sessionID            uint64
	followerID           string
	followerAddr         string
	term                 uint64
	streamBaseTerm       uint64
	streamBaseLSN        uint64
	streamBasePrefixHash uint64
	subID                uint64
	unsubscribe          func()
	skipLiveStream       bool
	startReady           atomic.Bool
	registering          bool  // protected by Replica.catchupMu
	fullSession          bool  // protected by Replica.catchupMu
	priorFullWipeRisk    bool  // protected by Replica.catchupMu
	hasLocalData         bool  // immutable after session creation
	fullStartedAtMS      int64 // protected by Replica.catchupMu
	liveSentLSN          atomic.Uint64

	mu                sync.Mutex
	deltaMode         bool
	delta             *catchupDeltaStream
	snapTerm          uint64
	snapLSN           uint64
	snapPrefixHash    uint64
	pinID             uint64
	unpin             func()
	allowedBlocks     map[string]int64
	allowedAux        map[string]int64
	servedFiles       map[string]bool
	lastActivityMono  time.Duration
	lastReplayLSN     int64
	aborted           bool
	abortErr          error
	closed            bool
	watchdog          sys.Timer
	allFilesServed    bool
	liveHighBatches   int
	lastLiveInterval  time.Duration
	liveSendInFlight  bool
	liveSendStartMono time.Duration
	liveSendBatchLen  uint64

	// gap and write pacing state of the replay passes on the primary.  s.mu
	// protects it.
	liveReplayPasses    int
	hasLiveReplayStart  bool
	liveReplayStartMono time.Duration
	hasPrevGap          bool
	prevGap             uint64
	prevProgressLSN     uint64
	prevProgressMono    time.Duration
	noShrinkPasses      int
	unpacedSnapshot     bool
	bestGap             uint64
	lastGapShrinkMono   time.Duration
	pacingTimer         sys.Timer
	pacingEnabled       bool
	paceInterval        time.Duration
	minPaceInterval     time.Duration
	healthyPacePasses   int
	pacingStartMono     time.Duration

	failureRecorded  atomic.Bool
	overflowRecorded atomic.Bool

	ctx        context.Context
	cancel     context.CancelFunc
	streamDone chan struct{}
}

func (s *primaryCatchupSession) setDeltaMode(delta bool) {
	s.mu.Lock()
	s.deltaMode = delta
	s.mu.Unlock()
}

func (s *primaryCatchupSession) isDeltaMode() bool {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.deltaMode
}

// a follower can report a live batch before its reply reaches the
// primary.  before EOF it can only replay the last delta chunk.
func (s *primaryCatchupSession) progressAllowedLocked(lsn, head uint64) bool {
	if lsn > head {
		return false
	}
	d := s.delta
	if d == nil {
		return true
	}
	if d.cached.EOF {
		return lsn <= max(s.snapLSN, s.liveSentLSN.Load())
	}
	records := d.cached.Records
	return len(records) != 0 && lsn >= d.previous.FromLSN && lsn <= records[len(records)-1].LSN
}

func (s *primaryCatchupSession) stopLiveSubscription(tail *Tail) {
	if tail != nil && s.subID != 0 {
		tail.DetachSubscriber(s.subID)
	}
}

func (s *primaryCatchupSession) setLastLiveInterval(d time.Duration) {
	s.mu.Lock()
	s.lastLiveInterval = d
	s.mu.Unlock()
}

func (s *primaryCatchupSession) beginLiveSend(nowMono time.Duration, batchLen uint64) {
	s.mu.Lock()
	s.liveSendInFlight = true
	s.liveSendStartMono = nowMono
	s.liveSendBatchLen = batchLen
	s.mu.Unlock()
}

func (s *primaryCatchupSession) endLiveSend() {
	s.mu.Lock()
	s.liveSendInFlight = false
	s.mu.Unlock()
}

func (s *primaryCatchupSession) estimatedLiveIntervalLocked(nowMono time.Duration, compute func(time.Duration, uint64) time.Duration) time.Duration {
	if s.liveSendInFlight && s.liveSendBatchLen > 0 && nowMono > s.liveSendStartMono {
		return max(s.lastLiveInterval, compute(nowMono-s.liveSendStartMono, s.liveSendBatchLen))
	}
	return s.lastLiveInterval
}

func (s *primaryCatchupSession) touch(nowMono time.Duration) {
	s.mu.Lock()
	s.lastActivityMono = nowMono
	s.mu.Unlock()
}

func (s *primaryCatchupSession) markAllFilesServed(nowMono time.Duration) {
	s.mu.Lock()
	s.allFilesServed = true
	s.lastActivityMono = nowMono
	s.mu.Unlock()
}

func (s *primaryCatchupSession) isAborted() (bool, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.aborted || s.closed, s.abortErr
}

func (s *primaryCatchupSession) markAborted(cause error) {
	s.mu.Lock()
	if !s.aborted {
		s.aborted = true
		s.abortErr = cause
	}
	s.mu.Unlock()
}

func (s *primaryCatchupSession) closeAndUnpin(abort bool, cause error) {
	s.mu.Lock()
	if abort && !s.aborted {
		s.aborted = true
		s.abortErr = cause
	}
	alreadyClosed := s.closed
	s.closed = true
	unpin := s.unpin
	s.unpin = nil
	if s.pacingTimer != nil {
		s.pacingTimer.Stop()
		s.pacingTimer = nil
	}
	watchdog := s.watchdog
	s.watchdog = nil
	s.mu.Unlock()

	if watchdog != nil {
		watchdog.Stop()
	}
	s.cancel()
	if s.unsubscribe != nil {
		s.unsubscribe()
	}
	if !alreadyClosed && s.streamDone != nil {
		<-s.streamDone
	}
	if unpin != nil {
		unpin()
	}
}

type followerCatchupReceiver struct {
	sessionID          uint64
	shardID            uint32
	catchupWAL         *wal.WAL
	mu                 sync.Mutex
	initialized        bool
	closing            bool
	lastLSN            uint64
	leaderCommittedLSN uint64
	err                error
	notifyCh           chan struct{}
}

func (recv *followerCatchupReceiver) signalLocked() {
	if recv.notifyCh != nil {
		close(recv.notifyCh)
		recv.notifyCh = make(chan struct{})
	}
}

var (
	errCatchupDeltaUnavailable = errors.New("cluster: catchup requires a snapshot")
	errCatchupPassSliceDone    = errors.New("cluster: catchup live replay pass slice complete")
	errCatchupPacingBudget     = fmt.Errorf("%w: catchup pacing budget expired", ErrCatchupStalled)
	errCatchupLiveOverflow     = fmt.Errorf("%w: live buffer overflow", ErrCatchupStalled)
)

func isCatchupLiveOverflowErr(err error) bool {
	if err == nil {
		return false
	}
	return errors.Is(err, errCatchupLiveOverflow) ||
		strings.Contains(err.Error(), errCatchupLiveOverflow.Error())
}

// the watchdog can remove a session before the first pull.  the
// follower needs the cause to count stalls and handle overflow separately.
func (r *Replica) recordCatchupFailureLocked(sessionID uint64, cause error) {
	if sessionID == 0 {
		return
	}
	if r.recentCatchupFailures == nil {
		r.recentCatchupFailures = make(map[uint64]error, maxRecentCatchupFailures)
	}
	if _, exists := r.recentCatchupFailures[sessionID]; exists {
		if cause == errCatchupLiveOverflow {
			r.recentCatchupFailures[sessionID] = cause
		}
		return
	}
	if len(r.catchupFailureOrder) >= maxRecentCatchupFailures {
		oldest := r.catchupFailureOrder[0]
		copy(r.catchupFailureOrder, r.catchupFailureOrder[1:])
		r.catchupFailureOrder = r.catchupFailureOrder[:len(r.catchupFailureOrder)-1]
		delete(r.recentCatchupFailures, oldest)
	}
	r.catchupFailureOrder = append(r.catchupFailureOrder, sessionID)
	r.recentCatchupFailures[sessionID] = cause
}

func (r *Replica) recordOverflowSession(sessionID uint64) {
	r.catchupMu.Lock()
	r.recordCatchupFailureLocked(sessionID, errCatchupLiveOverflow)
	r.catchupMu.Unlock()
}

func (r *Replica) clearCatchupFailureLocked(sessionID uint64) {
	if sessionID == 0 || r.recentCatchupFailures == nil {
		return
	}
	if _, ok := r.recentCatchupFailures[sessionID]; !ok {
		return
	}
	delete(r.recentCatchupFailures, sessionID)
	for i, id := range r.catchupFailureOrder {
		if id == sessionID {
			copy(r.catchupFailureOrder[i:], r.catchupFailureOrder[i+1:])
			r.catchupFailureOrder = r.catchupFailureOrder[:len(r.catchupFailureOrder)-1]
			break
		}
	}
}

func (r *Replica) wasSessionOverflowedLocked(sessionID uint64) bool {
	return r.recentCatchupFailures[sessionID] == errCatchupLiveOverflow
}

func (r *Replica) recordCatchupLiveOverflowForPeer(sess *primaryCatchupSession) {
	if sess == nil {
		return
	}
	r.recordOverflowSession(sess.sessionID)
	if !sess.overflowRecorded.CompareAndSwap(false, true) {
		return
	}
	if rep := r.Replicator(); rep != nil && sess.followerID != "" {
		sess.mu.Lock()
		defer sess.mu.Unlock()
		if sess.abortErr != errCatchupPacingBudget {
			interval := sess.estimatedLiveIntervalLocked(r.cfg.Clock.MonoNow(), r.computeCatchupPaceInterval)
			rep.recordCatchupOverflow(sess.followerID, interval)
		}
	}
}

func (r *Replica) clearCatchupSessionPacing(sessionID uint64) {
	if rep := r.Replicator(); rep != nil {
		rep.ClearCatchupSessionPacing(sessionID)
	}
}

func (r *Replica) primaryCatchupHeadLSN() uint64 {
	var head uint64
	if r.tail != nil {
		head = r.tail.MaxLSN()
	}
	if rep := r.Replicator(); rep != nil {
		if rh := rep.HeadLSN(); rh > head {
			head = rh
		}
	}
	if r.store != nil {
		if _, dur, _, _ := r.store.WALState(); dur > head {
			head = dur
		}
	}
	return head
}

func (r *Replica) catchupCloseAtRecords() uint64 {
	closeAt := uint64(catchupPreCloseConvergedRecords)
	if r.tail != nil {
		if maxRecs := uint64(r.tail.MaxRecords()); maxRecs > 0 {
			quarter := max(maxRecs/4, 1)
			if quarter < closeAt {
				closeAt = quarter
			}
		}
	}
	return closeAt
}

// catchupCanCloseLiveStream reports whether a follower at appliedLSN is close
// enough to headLSN in both record count and TailMaxBytes headroom to close
// Stream 0 safely without AppliedLSN+1 being evicted from Tail before
// Expanding replication begins.
func (r *Replica) catchupCanCloseLiveStream(appliedLSN, headLSN uint64) bool {
	var gap uint64
	if headLSN > appliedLSN {
		gap = headLSN - appliedLSN
	}
	if gap > r.catchupCloseAtRecords() {
		return false
	}
	if gap == 0 || r.tail == nil {
		return true
	}
	if maxBytes := r.tail.MaxBytes(); maxBytes > 0 {
		pendingBytes, _, inTail := r.tail.PendingInfo(appliedLSN + 1)
		if !inTail {
			return false
		}
		byteLimit := max(maxBytes/4, 1)
		if pendingBytes > byteLimit && (gap != 1 || pendingBytes > maxBytes/2) {
			return false
		}
	}
	return true
}

func (r *Replica) catchupMaxPaceInterval() time.Duration {
	maxInt := maxCatchupPaceInterval
	if tenth := r.catchupRPCTimeout() / 10; tenth > 0 && tenth < maxInt {
		maxInt = tenth
	}
	return maxInt
}

// catchupPacingBudget is the time that one catchup session can keep the
// writes of the shard paced.
func (r *Replica) catchupPacingBudget() time.Duration {
	return min(maxCatchupPacingBudget, catchupPacingBudgetStalls*r.catchupRPCTimeout())
}

// computeCatchupPaceInterval returns the pace interval for a follower that
// replayed dRecs records in dt.  paced writes then run at half the replay
// rate, so the gap gets smaller at half the replay rate or faster.
func (r *Replica) computeCatchupPaceInterval(dt time.Duration, dRecs uint64) time.Duration {
	maxInt := r.catchupMaxPaceInterval()
	if dt <= 0 || dRecs == 0 {
		return min(defaultCatchupPaceInterval, maxInt)
	}
	return min(max(2*dt/time.Duration(dRecs), time.Nanosecond), maxInt)
}

// startCatchupPacingLocked starts or changes the write pacing of sess.  the
// caller locks sess.mu and checks that sess is not closed or aborted, so a
// concurrent abort cannot leave the shard paced.
func (r *Replica) startCatchupPacingLocked(sess *primaryCatchupSession, nowMono, interval time.Duration) {
	if sess.unpacedSnapshot {
		return
	}
	if !sess.pacingEnabled {
		// snapshot flush can start pacing before the stall watchdog runs.
		// a slow flush must not extend the write delay past the budget.
		sess.pacingTimer = r.cfg.Clock.AfterFunc(r.catchupPacingBudget(), func() {
			sess.mu.Lock()
			defer sess.mu.Unlock()
			r.expireCatchupPacingLocked(sess)
		})
		sess.pacingEnabled = true
		sess.pacingStartMono = nowMono
	}
	sess.paceInterval = interval
	if rep := r.Replicator(); rep != nil {
		rep.setCatchupSessionPacing(sess.sessionID, sess.followerID, interval, sess.minPaceInterval)
	}
}

// catchupPacingExpiredLocked reports whether sess has kept the shard paced for
// the pacing budget.  the caller locks sess.mu.
func (r *Replica) catchupPacingExpiredLocked(sess *primaryCatchupSession, nowMono time.Duration) bool {
	budget := r.catchupPacingBudget()
	return sess.pacingEnabled && budget > 0 && nowMono-sess.pacingStartMono >= budget
}

// expireCatchupPacingLocked ends the write delay.  a full snapshot can
// take longer than the budget, so keep its files pinned until replay.
// the caller holds sess.mu.
func (r *Replica) expireCatchupPacingLocked(sess *primaryCatchupSession) {
	if sess.closed || sess.aborted || !sess.pacingEnabled {
		return
	}
	if sess.pacingTimer != nil {
		sess.pacingTimer.Stop()
		sess.pacingTimer = nil
	}
	sess.pacingEnabled = false
	retry := sess.deltaMode || sess.hasLiveReplayStart
	if rep := r.Replicator(); rep != nil {
		rep.expireCatchupPacing(sess.sessionID, sess.followerID, retry)
	}
	if !retry {
		// the gap must shrink during replay.  otherwise a follower that
		// applies records slower than the primary can hold the WAL forever.
		sess.unpacedSnapshot = true
		return
	}
	sess.aborted = true
	sess.abortErr = errCatchupPacingBudget
	if sess.failureRecorded.CompareAndSwap(false, true) {
		r.recordCatchupFailure(sess.deltaMode, catchupRolePrimary, catchupFailPacingBudget)
	}
	if r.addBG() {
		go func() {
			defer r.bgWG.Done()
			r.abortCatchupSessionPtr(sess, errCatchupPacingBudget)
		}()
	}
}

func (r *Replica) activateCatchupSessionPacing(sess *primaryCatchupSession, interval time.Duration) {
	if sess == nil {
		return
	}
	maxInt := r.catchupMaxPaceInterval()
	if interval <= 0 {
		interval = min(defaultCatchupPaceInterval, maxInt)
	} else if interval > maxInt {
		interval = maxInt
	}
	nowMono := r.cfg.Clock.MonoNow()
	sess.mu.Lock()
	defer sess.mu.Unlock()
	if sess.closed || sess.aborted {
		return
	}
	sess.healthyPacePasses = 0
	if sess.pacingEnabled && interval <= sess.minPaceInterval {
		return
	}
	sess.minPaceInterval = interval
	r.startCatchupPacingLocked(sess, nowMono, max(interval, sess.paceInterval))
}

func (r *Replica) nextUniqueCatchupSessionID(followerID string) uint64 {
	seq := r.nextCatchupSessionID.Add(1) & 0xffffffff
	if seq == 0 {
		seq = r.nextCatchupSessionID.Add(1) & 0xffffffff
	}
	seed := followerID
	if r.cfg.BootID != "" {
		seed = followerID + "\x00" + r.cfg.BootID
	}
	sid := (xxhash.Sum64String(seed) << 32) | seq
	if sid == 0 {
		sid = 1
	}
	return sid
}

func (r *Replica) registerCatchupSession(ctx context.Context, sess *primaryCatchupSession) (*primaryCatchupSession, error) {
	var wakeReport bool
	defer func() {
		if wakeReport && r.cfg.WakeReport != nil {
			r.cfg.WakeReport()
		}
	}()

	r.catchupMu.Lock()
	defer r.catchupMu.Unlock()
	if existing := r.catchupSessions[sess.sessionID]; existing != nil {
		return nil, fmt.Errorf("duplicate active catchup session %d (owner=%s)", sess.sessionID, existing.followerID)
	}
	// a follower has one receiver per shard.  a slow start can reach
	// this lock after its retry.  session IDs can change order on restart.
	var previous *primaryCatchupSession
	if sess.followerID != "" {
		// a retry can replace a session that is waiting for its live
		// sender.  once registration starts, it must finish first.
		if old := r.finishingCatchups[sess.followerID]; old != nil && (old.registering || old.startOrder > sess.startOrder) {
			return nil, ErrCatchupAborted
		}
		for _, active := range r.catchupSessions {
			if active.followerID == sess.followerID {
				if active.startOrder > sess.startOrder {
					return nil, ErrCatchupAborted
				}
				previous = active
				break
			}
		}
	}
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	// Enforce A2 full-snapshot wipe admission limit BEFORE deleting any
	// previous session so a refused request never tears down an active session.
	if sess.fullSession && sess.hasLocalData {
		block, blocked, wake := r.checkFullSnapshotAdmissionLocked(sess.followerID, sess.term, r.primarySnap.Load(), true)
		if blocked {
			wakeReport = wake
			return nil, &fullSnapshotBlockError{info: block}
		}
	}
	if previous != nil {
		if previous.fullSession && (previous.startReady.Load() || previous.priorFullWipeRisk) {
			if sess.fullSession {
				sess.priorFullWipeRisk = true
			} else if previous.followerID != "" {
				r.armFullSnapshotPostAbortHoldLocked(previous.followerID)
			}
		}
		delete(r.catchupSessions, previous.sessionID)
	}
	delete(r.finishingCatchups, sess.followerID)
	if r.catchupSessions == nil {
		r.catchupSessions = make(map[uint64]*primaryCatchupSession)
	}
	if sess.fullSession {
		sess.fullStartedAtMS = r.cfg.Clock.NowMS()
	}
	r.clearCatchupFailureLocked(sess.sessionID)
	r.catchupSessions[sess.sessionID] = sess
	return previous, nil
}

// HandleCatchupStart subscribes to the live tail before the snapshot cut.
// the snapshot holds its files and WAL pin until the session ends.
func (r *Replica) HandleCatchupStart(ctx context.Context, req CatchupStartReqMsg) CatchupStartRespMsg {
	startOrder := r.nextCatchupStart.Add(1)
	sessionID := req.SessionID
	isDeltaAttempt := !req.SkipLiveStream && !req.NeedsFullSnapshot && req.LocalLSN > 0 && req.LocalPrefixHash != 0
	rejectStartErr := func(delta bool, reason string, err error) CatchupStartRespMsg {
		errMsg := err.Error()
		r.recordCatchupFailure(delta, catchupRolePrimary, reason)
		if shouldLog, consecutive, suppressed := r.catchupWarns().startReject.Fail(
			r.cfg.Clock.MonoNow(), r.cfg.Clock.Now(), err,
		); shouldLog {
			args := []any{
				"shard_id", r.shardID,
				"shard_kind", shardKindNames[shardKindIndex(r.kind)],
				"node_id", r.nodeID,
				"follower_id", req.FollowerID,
				"session_id", sessionID,
				"reason", reason,
				"err", errMsg,
				"consecutive", consecutive,
				"suppressed", suppressed,
			}
			var blockErr *fullSnapshotBlockError
			if errors.As(err, &blockErr) {
				args = append(args,
					"block_reason", blockErr.info.Reason,
					"blocked_by", blockErr.info.BlockedBy,
					"blocked_since_ms", blockErr.info.SinceMS,
				)
			}
			r.log().Warn("cluster: catchup start rejected", args...)
		}
		return CatchupStartRespMsg{
			ShardID:   r.shardID,
			SessionID: sessionID,
			OK:        false,
			ErrMsg:    errMsg,
		}
	}
	rejectStart := func(delta bool, reason, errMsg string) CatchupStartRespMsg {
		return rejectStartErr(delta, reason, errors.New(errMsg))
	}

	if req.ShardID != r.shardID {
		return rejectStart(isDeltaAttempt, catchupFailStartRejected, fmt.Sprintf("wrong shard %d, expected %d", req.ShardID, r.shardID))
	}

	if err := ctx.Err(); err != nil {
		return rejectStart(isDeltaAttempt, classifyCatchupStartErr(err), err.Error())
	}

	if r.cfg.Coordinator != nil {
		if err := r.CheckPrimaryRead(); err != nil {
			return rejectStart(isDeltaAttempt, catchupFailStartRejected, err.Error())
		}
	}

	ps := r.primarySnap.Load()
	if ps == nil || ps.mode != ModePrimary || !r.open.Load() {
		return rejectStart(isDeltaAttempt, catchupFailStartRejected, ErrNotPrimary.Error())
	}
	curTerm := ps.term

	if sessionID == 0 {
		sessionID = r.nextUniqueCatchupSessionID(req.FollowerID)
	}

	// Bind shard identity metadata on Tail so subscriber overflow warnings and
	// counters carry the exact shard_id and shard_kind.
	r.tail.SetShardMeta(r.shardID, r.kind)

	if req.SkipLiveStream && r.snap == nil {
		return rejectStart(false, catchupFailStartRejected, ErrSnapshotUnsupported.Error())
	}

	var (
		subID          uint64
		liveCh         <-chan wal.Record
		snapLSN        uint64
		snapTerm       uint64
		snapPrefixHash uint64
		unsubscribe    func()
	)
	if req.SkipLiveStream {
		// Prewarm copy-only session: pin a snapshot without attaching a live
		// Tail subscriber so bulk immutable files can transfer on a slow link
		// without overflowing the bounded live buffer.
		snapTerm, snapLSN, snapPrefixHash = r.tail.HeadState()
	} else {
		// Atomically capture (snapLSN, snapTerm, snapPrefixHash) and attach
		// the live stream to the bounded in-memory tail before flushing dirty runs.
		subID, liveCh, snapLSN, snapTerm, snapPrefixHash, unsubscribe = r.tail.SubscribeWithState(0, r.cfg.CatchupLiveBufSize)
	}
	if snapTerm == 0 {
		snapTerm = curTerm
	}

	// Ensure snapLSN / snapPrefixHash reflect durable store state when the tail
	// has not yet seen writes in this process (for example right after restart).
	if snapLSN == 0 {
		stTerm, stDur, _, stHash := r.store.WALState()
		if stDur > 0 {
			snapLSN = stDur
			snapPrefixHash = stHash
			if stTerm > 0 {
				snapTerm = stTerm
			}
		}
	}

	// the RPC and the session can each stop the scan.  the live stream
	// still needs the session after the RPC returns.
	ctx, cancelStart := context.WithCancel(ctx)
	defer cancelStart()
	sessCtx, cancel := context.WithCancel(context.Background())
	sess := &primaryCatchupSession{
		startOrder:           startOrder,
		sessionID:            sessionID,
		followerID:           req.FollowerID,
		followerAddr:         req.FollowerAddr,
		term:                 curTerm,
		streamBaseTerm:       snapTerm,
		streamBaseLSN:        snapLSN,
		streamBasePrefixHash: snapPrefixHash,
		snapTerm:             snapTerm,
		snapLSN:              snapLSN,
		snapPrefixHash:       snapPrefixHash,
		subID:                subID,
		unsubscribe:          unsubscribe,
		skipLiveStream:       req.SkipLiveStream,
		lastActivityMono:     r.cfg.Clock.MonoNow(),
		ctx:                  sessCtx,
		cancel: func() {
			cancelStart()
			cancel()
		},
	}
	if !req.SkipLiveStream {
		sess.streamDone = make(chan struct{})
	}

	ps2 := r.primarySnap.Load()
	if ps2 == nil || ps2.mode != ModePrimary || !r.open.Load() || ps2.term != curTerm || (!req.SkipLiveStream && !r.addBG()) {
		cancel()
		if unsubscribe != nil {
			unsubscribe()
		}
		return rejectStart(isDeltaAttempt, catchupFailStartRejected, ErrNotPrimary.Error())
	}
	if rep := r.Replicator(); rep != nil && !req.SkipLiveStream {
		sess.unpacedSnapshot = rep.isUnpacedSnapshot(sess.followerID)
	}
	forceUnpaced := sess.unpacedSnapshot
	tryDelta := isDeltaAttempt && !forceUnpaced && snapLSN >= req.LocalLSN
	sess.deltaMode = tryDelta
	sess.fullSession = !tryDelta
	sess.hasLocalData = req.HasLocalData || req.LocalLSN > 0 || req.LocalPrefixHash != 0
	previous, err := r.registerCatchupSession(ctx, sess)
	if err != nil {
		if !req.SkipLiveStream {
			r.bgWG.Done()
		}
		cancel()
		if unsubscribe != nil {
			unsubscribe()
		}
		return rejectStartErr(tryDelta, classifyCatchupStartErr(err), err)
	}
	if rep := r.Replicator(); rep != nil && req.FollowerID != "" {
		rep.ClearExpandingPacing(req.FollowerID)
	}
	if previous != nil {
		previous.closeAndUnpin(true, ErrCatchupAborted)
		r.clearCatchupSessionPacing(previous.sessionID)
	}

	// Activate overflow/need_catchup pacing BEFORE waiting for commit or
	// flushing dirty memtables/snapshots so writes during FlushForSnapshot
	// do not overflow the live subscriber before pacing takes effect.
	if !req.SkipLiveStream || req.PacePrewarm {
		if rep := r.Replicator(); rep != nil {
			if paceInt, paced := rep.PeerNeedCatchupPaceInterval(sess.followerID); paced {
				r.activateCatchupSessionPacing(sess, min(paceInt, r.catchupMaxPaceInterval()))
			}
		}
	}

	if !req.SkipLiveStream {
		// Start draining Stream 0 to the follower immediately so concurrent writes
		// during cold flushing do not overflow the live subscriber buffer.
		go func() {
			defer r.bgWG.Done()
			r.runCatchupLiveStream(sess, liveCh)
		}()
	}

	resp := CatchupStartRespMsg{
		ShardID:    r.shardID,
		OK:         true,
		SessionID:  sessionID,
		Term:       curTerm,
		SnapLSN:    snapLSN,
		PrefixHash: snapPrefixHash,
	}

	// Fast path: when the follower has a non-diverged WAL prefix and does not
	// require a full cold snapshot, verify its anchor against Tail or the shared
	// WAL index and ship only the missing WAL delta records without flushing or
	// pinning cold blocks.
	if tryDelta {
		if snapLSN > 0 {
			if waitErr := r.waitCommittedForCatchup(ctx, snapLSN); waitErr != nil {
				r.abortCatchupSessionPtr(sess, waitErr)
				return rejectStart(true, classifyCatchupStartErr(waitErr), fmt.Sprintf("wait committed for delta catchup: %v", waitErr))
			}
		}
		var deltas []wal.Record
		var ok bool
		stream := req.SupportsDeltaStream && req.LocalLSN < snapLSN && r.cfg.WALCoord != nil && r.cfg.WALCoord.WAL() != nil
		if stream {
			ok = r.tryPrepareDeltaStream(ctx, sess, req)
		} else {
			deltas, ok = r.tryCollectDeltaRecords(
				ctx, req.LocalTerm, req.LocalLSN, req.LocalPrefixHash,
				snapTerm, snapLSN, snapPrefixHash,
			)
		}
		aborted, cause := sess.isAborted()
		switch {
		case aborted && cause == nil:
			cause = ErrCatchupAborted
		case !aborted && r.Mode() != ModePrimary:
			cause = ErrNotPrimary
		case !aborted:
			cause = ctx.Err()
		}
		if cause != nil {
			reason := classifyCatchupStartErr(cause)
			if r.tail.IsOverflowed(sess.subID) {
				reason = catchupFailTailOverflow
			}
			r.abortCatchupSessionPtr(sess, cause)
			return rejectStart(true, reason, cause.Error())
		}
		if ok {
			if !stream {
				sess.markAllFilesServed(r.cfg.Clock.MonoNow())
			}
			r.armCatchupWatchdog(sess)
			r.catchupWarns().startReject.Succeed()
			resp.DeltaMode = true
			resp.DeltaStream = stream
			resp.DeltaRecords = deltas
			r.cfg.metrics.recordCatchupStreamTX(deltaPayloadBytes(deltas))
			sess.startReady.Store(true)
			return resp
		}
		if err := r.promoteSessionToFull(sess); err != nil {
			r.abortCatchupSessionPtr(sess, err)
			return rejectStartErr(false, catchupFailStartRejected, err)
		}
	}

	if r.snap != nil {
		// Wait for all mutations and deletes up to snapLSN to commit before
		// flushing dirty hot runs and pinning immutable cold blocks and aux
		// spill segments. Cancel if either the RPC context or the catchup
		// session cancels.
		var flushErr error
		if snapLSN > 0 {
			flushErr = r.waitCommittedForCatchup(ctx, snapLSN)
		}
		if flushErr == nil {
			flushErr = r.snap.FlushForSnapshot(ctx, snapLSN, r.cfg.CatchupFlushBytesPerSec)
		}
		if flushErr == nil {
			flushErr = ctx.Err()
		}
		if flushErr != nil {
			if !sess.skipLiveStream {
				if _, cause := sess.isAborted(); isCatchupLiveOverflowErr(cause) || (r.tail != nil && r.tail.IsOverflowed(sess.subID)) {
					r.recordCatchupLiveOverflowForPeer(sess)
					r.abortCatchupSessionPtr(sess, errCatchupLiveOverflow)
					return rejectStart(false, catchupFailTailOverflow, errCatchupLiveOverflow.Error())
				}
			}
			r.abortCatchupSessionPtr(sess, flushErr)
			return rejectStart(false, classifyCatchupStartErr(flushErr), fmt.Sprintf("flush dirty for snapshot: %v", flushErr))
		}
		sess.touch(r.cfg.Clock.MonoNow())
		var (
			reusable      ReusableSnapshotStore
			hasReusable   bool
			instBefore    uint64
			pinID         uint64
			actualSnapLSN uint64
			files         []SnapshotFile
			unpin         func()
			err           error
		)
		if rs, ok := r.snap.(ReusableSnapshotStore); ok {
			reusable = rs
			hasReusable = true
			instBefore = rs.SnapshotInstanceID()
		}
		if store, ok := r.snap.(interface {
			PinSnapshotWithHandleContext(context.Context, uint64) (uint64, uint64, []SnapshotFile, func(), error)
		}); ok {
			pinID, actualSnapLSN, files, unpin, err = store.PinSnapshotWithHandleContext(ctx, snapLSN)
		} else {
			pinID, actualSnapLSN, files, unpin, err = r.snap.PinSnapshotWithHandle(snapLSN)
		}
		if err != nil {
			var released *shard.WALPinReleasedError
			if r.cfg.OnCatchupUnpin != nil && errors.As(err, &released) {
				r.cfg.OnCatchupUnpin()
			}
			if !sess.skipLiveStream {
				if _, cause := sess.isAborted(); isCatchupLiveOverflowErr(cause) || (r.tail != nil && r.tail.IsOverflowed(sess.subID)) {
					r.recordCatchupLiveOverflowForPeer(sess)
					r.abortCatchupSessionPtr(sess, errCatchupLiveOverflow)
					return rejectStart(false, catchupFailTailOverflow, errCatchupLiveOverflow.Error())
				}
			}
			if errors.Is(err, context.Canceled) {
				if _, cause := sess.isAborted(); cause != nil {
					err = cause
				}
			}
			r.abortCatchupSessionPtr(sess, err)
			return rejectStart(false, classifyCatchupStartErr(err), fmt.Sprintf("pin catchup snapshot: %v", err))
		}
		if unpin != nil && r.cfg.OnCatchupUnpin != nil {
			rawUnpin := unpin
			notify := r.cfg.OnCatchupUnpin
			var notifyOnce sync.Once
			unpin = func() {
				rawUnpin()
				notifyOnce.Do(notify)
			}
		}
		if actualSnapLSN < snapLSN {
			unpin()
			abortErr := fmt.Errorf("%w: pinned snapshot lsn %d < requested snap lsn %d", ErrCatchupAborted, actualSnapLSN, snapLSN)
			r.abortCatchupSessionPtr(sess, abortErr)
			return rejectStart(false, catchupFailStartRejected, abortErr.Error())
		}
		if actualSnapLSN > snapLSN {
			if waitErr := r.waitCommittedForCatchup(ctx, actualSnapLSN); waitErr != nil {
				unpin()
				if !sess.skipLiveStream {
					if _, cause := sess.isAborted(); isCatchupLiveOverflowErr(cause) || (r.tail != nil && r.tail.IsOverflowed(sess.subID)) {
						r.recordCatchupLiveOverflowForPeer(sess)
						r.abortCatchupSessionPtr(sess, errCatchupLiveOverflow)
						return rejectStart(false, catchupFailTailOverflow, errCatchupLiveOverflow.Error())
					}
				}
				r.abortCatchupSessionPtr(sess, waitErr)
				return rejectStart(false, classifyCatchupStartErr(waitErr), fmt.Sprintf("wait committed for pinned snapshot: %v", waitErr))
			}
			actualTerm, actualHash, ok := r.lookupRecordState(ctx, actualSnapLSN)
			if !ok || actualTerm > curTerm {
				unpin()
				abortErr := fmt.Errorf("%w: cannot resolve pinned snapshot state at lsn %d (found=%v term=%d curTerm=%d)",
					ErrCatchupAborted, actualSnapLSN, ok, actualTerm, curTerm)
				r.abortCatchupSessionPtr(sess, abortErr)
				return rejectStart(false, catchupFailStartRejected, abortErr.Error())
			}
			snapLSN = actualSnapLSN
			snapPrefixHash = actualHash
			if actualTerm > 0 {
				snapTerm = actualTerm
			}
			resp.SnapLSN = snapLSN
			resp.PrefixHash = snapPrefixHash
		}

		allowedBlocks := make(map[string]int64, len(files))
		allowedAux := make(map[string]int64)
		var blocks []CatchupBlockInfo
		var auxSegs []CatchupAuxInfo
		for _, f := range files {
			switch f.Family {
			case SnapshotFamilyBlock:
				allowedBlocks[f.Name] = f.Size
				blocks = append(blocks, CatchupBlockInfo{
					Filename: f.Name,
					Size:     f.Size,
					Checksum: f.Checksum,
				})
			case SnapshotFamilyAux:
				allowedAux[f.Name] = f.Size
				auxSegs = append(auxSegs, CatchupAuxInfo{
					Filename: f.Name,
					Size:     f.Size,
					Checksum: f.Checksum,
				})
			default:
				// no chunk message moves this file.  an OK response here
				// gives the follower a snapshot with a file missing.
				unpin()
				err := fmt.Errorf("cluster: snapshot file %q has unknown family %d", f.Name, f.Family)
				r.abortCatchupSessionPtr(sess, err)
				return rejectStart(false, catchupFailStartRejected, err.Error())
			}
		}

		if r.Mode() != ModePrimary {
			unpin()
			r.abortCatchupSessionPtr(sess, ErrNotPrimary)
			return rejectStart(false, catchupFailStartRejected, ErrNotPrimary.Error())
		}

		var snapInstanceID uint64
		if hasReusable {
			instAfter := reusable.SnapshotInstanceID()
			if instBefore != 0 && instAfter != instBefore {
				unpin()
				abortErr := fmt.Errorf("%w: snapshot instance rotated during pin", ErrCatchupAborted)
				r.abortCatchupSessionPtr(sess, abortErr)
				return rejectStart(false, catchupFailStartRejected, abortErr.Error())
			}
			if instAfter != 0 && instBefore == instAfter {
				snapInstanceID = instAfter
			}
		}

		sess.mu.Lock()
		if sess.aborted || sess.closed {
			abortErr := sess.abortErr
			sess.mu.Unlock()
			unpin()
			if abortErr == nil {
				abortErr = ErrCatchupAborted
			}
			reason := classifyCatchupStartErr(abortErr)
			if !sess.skipLiveStream && r.tail.IsOverflowed(sess.subID) {
				reason = catchupFailTailOverflow
			}
			return rejectStart(false, reason, abortErr.Error())
		}
		if err := ctx.Err(); err != nil {
			sess.mu.Unlock()
			unpin()
			r.abortCatchupSessionPtr(sess, err)
			return rejectStart(false, classifyCatchupStartErr(err), err.Error())
		}
		sess.snapTerm = snapTerm
		sess.snapLSN = snapLSN
		sess.snapPrefixHash = snapPrefixHash
		sess.pinID = pinID
		sess.unpin = unpin
		sess.allowedBlocks = allowedBlocks
		sess.allowedAux = allowedAux
		sess.servedFiles = make(map[string]bool, len(allowedBlocks)+len(allowedAux))
		// Zero-byte snapshot files (such as Pebble marker and empty log files)
		// require no chunk RPCs, so pre-mark them as served to allow the stall
		// timeout to relax cleanly once all non-empty files finish streaming.
		for name, sz := range allowedBlocks {
			if sz == 0 {
				sess.servedFiles["b:"+name] = true
			}
		}
		for name, sz := range allowedAux {
			if sz == 0 {
				sess.servedFiles["a:"+name] = true
			}
		}
		sess.lastActivityMono = r.cfg.Clock.MonoNow()
		if len(sess.servedFiles) >= len(allowedBlocks)+len(allowedAux) {
			sess.allFilesServed = true
		}
		sess.mu.Unlock()

		resp.EngineTag = r.snap.SnapshotEngineTag()
		resp.ColdBlocks = blocks
		resp.AuxSegments = auxSegs
		resp.SnapshotInstanceID = snapInstanceID
	} else {
		r.abortCatchupSessionPtr(sess, ErrSnapshotUnsupported)
		return rejectStart(false, catchupFailStartRejected, ErrSnapshotUnsupported.Error())
	}

	if forceUnpaced {
		if rep := r.Replicator(); rep != nil {
			rep.clearUnpacedSnapshot(sess.followerID)
		}
	}
	r.armCatchupWatchdog(sess)
	r.catchupWarns().startReject.Succeed()
	sess.startReady.Store(true)
	return resp
}

func (r *Replica) lookupRecordState(ctx context.Context, lsn uint64) (term, prefixHash uint64, ok bool) {
	if lsn == 0 {
		return 0, 0, true
	}
	if r.tail != nil {
		if t, h, found := r.tail.StateAt(lsn); found {
			return t, h, true
		}
	}
	if stTerm, stDur, _, stHash := r.store.WALState(); stDur == lsn && stHash != 0 {
		return stTerm, stHash, true
	}
	if r.cfg.WALCoord == nil || r.cfg.WALCoord.WAL() == nil {
		return 0, 0, false
	}
	w := r.cfg.WALCoord.WAL()
	if anchor, found := walShardResetAnchor(w, r.shardID); found && anchor.LSN == lsn && anchor.PrefixHash != 0 {
		return anchor.Term, anchor.PrefixHash, true
	}
	var foundTerm, foundHash uint64
	var found bool
	err := w.ReplayShardRangeContext(ctx, r.shardID, lsn, lsn, wal.ReplayLimits{}, func(rec wal.Record) error {
		if rec.LSN == lsn && rec.PrefixHash != 0 {
			foundTerm = rec.Term
			foundHash = rec.PrefixHash
			found = true
		}
		return nil
	})
	if err != nil || !found {
		return 0, 0, false
	}
	return foundTerm, foundHash, true
}

func (r *Replica) waitCommittedForCatchup(ctx context.Context, snapLSN uint64) error {
	if snapLSN == 0 {
		return nil
	}
	timeout := maxCatchupWaitCommittedWindow
	if r.cfg.CatchupStallTimeout > 0 && r.cfg.CatchupStallTimeout < timeout {
		timeout = r.cfg.CatchupStallTimeout
	}
	waitCtx, cancelWait := withClockTimeout(ctx, r.cfg.Clock, timeout)
	err := r.WaitCommitted(waitCtx, snapLSN)
	cancelWait()
	if err != nil {
		if errors.Is(context.Cause(waitCtx), context.DeadlineExceeded) && ctx.Err() == nil {
			return fmt.Errorf("%w: wait committed lsn %d timed out", ErrCatchupStalled, snapLSN)
		}
		return err
	}
	return nil
}

func catchupDeltaReplayLimits(coord *wal.NodeWALCoordinator) wal.ReplayLimits {
	vol, _ := coord.DiskSpaceByVolume()
	if !vol.Known || vol.TotalBytes == 0 {
		// before the first disk probe, read the WAL volume without
		// changing which writes the node accepts.
		vol.FreeBytes, vol.TotalBytes, vol.Known = coord.WAL().DiskSpace()
	}
	if !vol.Known || vol.TotalBytes == 0 || vol.DiskFull {
		return wal.ReplayLimits{MaxSegments: minCatchupDeltaSegments, MaxBytes: minCatchupDeltaScanBytes}
	}

	// leave room for new writes while replay pins the oldest segment.
	// small segments still need a separate limit on the number of pins.
	bytes := clampInt64(int64(vol.FreeBytes/10), minCatchupDeltaScanBytes, maxCatchupDeltaScanBytes)
	segments := clampInt64(bytes/coord.WAL().SegmentBytes(), minCatchupDeltaSegments, maxCatchupDeltaSegments)
	return wal.ReplayLimits{MaxSegments: int(segments), MaxBytes: bytes}
}

func (r *Replica) tryPrepareDeltaStream(ctx context.Context, sess *primaryCatchupSession, req CatchupStartReqMsg) bool {
	if sess.snapPrefixHash == 0 || sess.snapLSN-req.LocalLSN > defaultMaxCatchupStreamDeltaBytes/replRecordHeaderBytes {
		r.cfg.metrics.recordDeltaFallback("invalid_target")
		return false
	}
	coord := r.cfg.WALCoord
	w := coord.WAL()
	pinnedAt := r.cfg.Clock.MonoNow()
	unpin := coord.PinShard(r.shardID, req.LocalLSN)
	d := &catchupDeltaStream{
		w: w, gen: w.ShardResetGen(r.shardID), limits: catchupDeltaReplayLimits(coord),
		lastLSN: req.LocalLSN, lastTerm: req.LocalTerm, lastHash: req.LocalPrefixHash,
		clock: r.cfg.Clock, scanInterval: max(r.catchupRPCTimeout()/2, time.Millisecond),
	}
	d.advancePin = func(next uint64) {
		// pin the unread suffix before releasing the old pin.  the
		// cached reply covers a retry after reclaim deletes its segment.
		releaseOld := unpin
		unpin = coord.PinShard(r.shardID, next)
		releaseOld()
		if r.cfg.OnCatchupUnpin != nil {
			r.cfg.OnCatchupUnpin()
		}
	}
	release := func() {
		scanned := d.close()
		unpin()
		r.cfg.metrics.recordDeltaUnpin(scanned, r.cfg.Clock.MonoNow()-pinnedAt)
		if r.cfg.OnCatchupUnpin != nil {
			r.cfg.OnCatchupUnpin()
		}
	}
	if err := d.verifyAnchor(ctx, r.tail, r.shardID, sess.snapLSN); err != nil || d.gen != w.ShardResetGen(r.shardID) {
		if errors.Is(err, wal.ErrReplayLimit) || errors.Is(err, wal.ErrReplayPaused) {
			r.cfg.metrics.recordDeltaFallback("scan_limit")
		} else if ctx.Err() == nil {
			r.cfg.metrics.recordDeltaFallback("anchor")
		}
		release()
		return false
	}
	sess.mu.Lock()
	if sess.closed || sess.aborted || ctx.Err() != nil {
		sess.mu.Unlock()
		release()
		return false
	}
	sess.delta = d
	sess.unpin = release
	sess.lastActivityMono = r.cfg.Clock.MonoNow()
	sess.mu.Unlock()
	return true
}

func (r *Replica) tryCollectDeltaRecords(
	ctx context.Context,
	localTerm uint64,
	localLSN uint64,
	localPrefixHash uint64,
	snapTerm uint64,
	snapLSN uint64,
	snapPrefixHash uint64,
) ([]wal.Record, bool) {
	if ctx.Err() != nil || localLSN == 0 || localPrefixHash == 0 || snapLSN < localLSN {
		return nil, false
	}
	if snapLSN-localLSN > maxCatchupInlineDeltaBytes/replRecordHeaderBytes {
		return nil, false
	}
	if localLSN == snapLSN {
		if snapPrefixHash != 0 && snapPrefixHash == localPrefixHash && (localTerm == 0 || snapTerm == 0 || localTerm == snapTerm) {
			return nil, true
		}
		return nil, false
	}

	appendFromTail := func(dst []wal.Record, curLSN, curHash uint64, totalBytes int) ([]wal.Record, int, bool) {
		prevLSN, prevHash, ok := r.tail.PrevStateFor(curLSN + 1)
		if !ok || prevLSN != curLSN || curHash == 0 || prevHash == 0 || prevHash != curHash {
			return nil, 0, false
		}
		want := curLSN + 1
		for want <= snapLSN {
			budget := maxCatchupInlineDeltaBytes - totalBytes
			if budget <= 0 || ctx.Err() != nil {
				return nil, 0, false
			}
			recs, inTail := r.tail.Range(want, budget)
			if !inTail || len(recs) == 0 {
				return nil, 0, false
			}
			for _, rec := range recs {
				if rec.LSN > snapLSN {
					break
				}
				if ctx.Err() != nil || rec.LSN != want || rec.Type == wal.RecShardReset {
					return nil, 0, false
				}
				recSize := replRecordHeaderBytes + len(rec.Payload)
				if totalBytes+recSize > maxCatchupInlineDeltaBytes {
					return nil, 0, false
				}
				totalBytes += recSize
				dst = append(dst, rec)
				want++
			}
		}
		if len(dst) == 0 {
			return nil, 0, false
		}
		last := dst[len(dst)-1]
		if last.LSN != snapLSN || (snapPrefixHash != 0 && last.PrefixHash != 0 && last.PrefixHash != snapPrefixHash) {
			return nil, 0, false
		}
		return dst, totalBytes, true
	}

	if recs, _, ok := appendFromTail(nil, localLSN, localPrefixHash, 0); ok {
		return recs, true
	}

	if r.cfg.WALCoord == nil || r.cfg.WALCoord.WAL() == nil {
		return nil, false
	}
	w := r.cfg.WALCoord.WAL()
	var (
		anchorMatched bool
		deltas        []wal.Record
		totalBytes    int
		lastLSN       uint64
		lastHash      uint64
	)
	replayFrom := localLSN
	if anchor, ok := walShardResetAnchor(w, r.shardID); ok &&
		anchor.LSN == localLSN &&
		anchor.PrefixHash == localPrefixHash &&
		(localTerm == 0 || anchor.Term == localTerm) {
		anchorMatched = true
		lastLSN = anchor.LSN
		lastHash = anchor.PrefixHash
		replayFrom = localLSN + 1
	}
	limits := catchupDeltaReplayLimits(r.cfg.WALCoord)
	err := w.ReplayShardRangeContext(ctx, r.shardID, replayFrom, snapLSN, limits, func(rec wal.Record) error {
		if !anchorMatched {
			if rec.LSN != localLSN || rec.PrefixHash != localPrefixHash || (localTerm != 0 && rec.Term != localTerm) {
				return errCatchupDeltaUnavailable
			}
			anchorMatched = true
			lastLSN = rec.LSN
			lastHash = rec.PrefixHash
			return nil
		}
		if rec.Type == wal.RecShardReset || rec.LSN != lastLSN+1 {
			return errCatchupDeltaUnavailable
		}
		recSize := replRecordHeaderBytes + len(rec.Payload)
		if totalBytes+recSize > maxCatchupInlineDeltaBytes {
			return errCatchupDeltaUnavailable
		}
		totalBytes += recSize
		deltas = append(deltas, cloneWALRecord(rec))
		lastLSN = rec.LSN
		lastHash = rec.PrefixHash
		return nil
	})
	if err != nil || !anchorMatched {
		return nil, false
	}
	if lastLSN == snapLSN {
		if snapPrefixHash != 0 && lastHash != 0 && lastHash != snapPrefixHash {
			return nil, false
		}
		return deltas, true
	}
	if lastLSN < snapLSN {
		if combined, _, ok := appendFromTail(deltas, lastLSN, lastHash, totalBytes); ok {
			return combined, true
		}
	}
	return nil, false
}

func (r *Replica) armCatchupWatchdog(sess *primaryCatchupSession) {
	timeout := r.cfg.CatchupStallTimeout
	if timeout <= 0 {
		timeout = defaultCatchupStallTimeout
	}
	// Once all cold/aux files have been downloaded, allow a wider bounded
	// inactivity window for local replay and CatchupDone rather than
	// permanently disarming the watchdog (which would leak pinned blocks if the
	// follower crashed after receiving the last chunk).
	replayTimeout := 4 * timeout
	var schedule func(wait time.Duration)
	schedule = func(wait time.Duration) {
		if wait <= 0 {
			wait = time.Millisecond
		}
		sess.mu.Lock()
		if sess.closed || sess.aborted {
			sess.mu.Unlock()
			return
		}
		sess.watchdog = r.cfg.Clock.AfterFunc(wait, func() {
			nowMono := r.cfg.Clock.MonoNow()
			sess.mu.Lock()
			if sess.closed || sess.aborted {
				sess.mu.Unlock()
				return
			}
			idle := nowMono - sess.lastActivityMono
			limit := timeout
			allFilesServed := sess.allFilesServed
			deltaMode := sess.deltaMode
			if r.catchupPacingExpiredLocked(sess, nowMono) {
				r.expireCatchupPacingLocked(sess)
				if sess.aborted {
					sess.mu.Unlock()
					return
				}
			}
			pacingEnabled := sess.pacingEnabled
			var pacingLeft time.Duration
			if pacingEnabled {
				pacingLeft = sess.pacingStartMono + r.catchupPacingBudget() - nowMono
			}
			// a paced session gets one CatchupStallTimeout of idle time, so a
			// stalled or dead follower cannot keep the shard paced.
			if allFilesServed && !pacingEnabled {
				limit = replayTimeout
				// the fallback cannot slow writes.  a follower that applies
				// fewer records than the primary adds can hold the WAL pin
				// forever even while its applied LSN advances.
				if sess.unpacedSnapshot && sess.hasPrevGap {
					idle = max(idle, nowMono-sess.lastGapShrinkMono)
				}
			}
			sess.mu.Unlock()
			if idle >= limit {
				if sess.failureRecorded.CompareAndSwap(false, true) {
					r.recordCatchupFailure(deltaMode, catchupRolePrimary, catchupFailStallTimeout)
				}
				if shouldLog, consecutive, suppressed := r.catchupWarns().watchdog.Fail(
					nowMono, r.cfg.Clock.Now(), ErrCatchupStalled,
				); shouldLog {
					r.log().Warn("cluster: primary catchup watchdog stall timeout",
						"shard_id", r.shardID,
						"shard_kind", shardKindNames[shardKindIndex(r.kind)],
						"node_id", r.nodeID,
						"follower_id", sess.followerID,
						"session_id", sess.sessionID,
						"idle_ms", idle.Milliseconds(),
						"limit_ms", limit.Milliseconds(),
						"all_files_served", allFilesServed,
						"consecutive", consecutive,
						"suppressed", suppressed,
					)
				}
				sess.markAborted(ErrCatchupStalled)
				r.clearCatchupSessionPacing(sess.sessionID)
				if r.addBG() {
					go func() {
						defer r.bgWG.Done()
						r.abortCatchupSessionPtr(sess, ErrCatchupStalled)
					}()
				}
				return
			}
			rem := min(max(limit-idle, time.Millisecond), timeout)
			if pacingLeft > 0 {
				rem = min(rem, pacingLeft)
			}
			schedule(rem)
		})
		sess.mu.Unlock()
	}
	schedule(timeout)
}

func (r *Replica) runCatchupLiveStream(sess *primaryCatchupSession, liveCh <-chan wal.Record) {
	defer close(sess.streamDone)

	recordOverflow := func() {
		sess.markAborted(errCatchupLiveOverflow)
		r.recordCatchupLiveOverflowForPeer(sess)
		if sess.failureRecorded.CompareAndSwap(false, true) {
			r.recordCatchupFailure(sess.isDeltaMode(), catchupRolePrimary, catchupFailTailOverflow)
		}
		if shouldLog, consecutive, suppressed := r.catchupWarns().overflow.Fail(
			r.cfg.Clock.MonoNow(), r.cfg.Clock.Now(), errCatchupLiveOverflow,
		); shouldLog {
			r.log().Warn("cluster: primary catchup live stream tail overflow",
				"shard_id", r.shardID,
				"shard_kind", shardKindNames[shardKindIndex(r.kind)],
				"node_id", r.nodeID,
				"follower_id", sess.followerID,
				"session_id", sess.sessionID,
				"sub_id", sess.subID,
				"snap_lsn", sess.streamBaseLSN,
				"consecutive", consecutive,
				"suppressed", suppressed,
			)
		}
	}

	abortLiveStream := func(cause error, reason string) {
		if reason == catchupFailTailOverflow {
			recordOverflow()
		} else {
			sess.markAborted(cause)
			if sess.failureRecorded.CompareAndSwap(false, true) {
				r.recordCatchupFailure(sess.isDeltaMode(), catchupRolePrimary, reason)
			}
			if shouldLog, consecutive, suppressed := r.catchupWarns().liveAbort.Fail(
				r.cfg.Clock.MonoNow(), r.cfg.Clock.Now(), cause,
			); shouldLog {
				r.log().Warn("cluster: primary catchup live stream aborted",
					"shard_id", r.shardID,
					"shard_kind", shardKindNames[shardKindIndex(r.kind)],
					"node_id", r.nodeID,
					"follower_id", sess.followerID,
					"session_id", sess.sessionID,
					"reason", reason,
					"err", cause,
					"consecutive", consecutive,
					"suppressed", suppressed,
				)
			}
		}
		if r.addBG() {
			go func() {
				defer r.bgWG.Done()
				r.abortCatchupSessionPtr(sess, cause)
			}()
		}
	}

	batch := make([]wal.Record, 0, defaultCatchupLiveBatchMax)
	var (
		pendingRec wal.Record
		hasPending bool
	)
	for {
		clear(batch)
		batch = batch[:0]
		batchBytes := catchupLiveBatchHeaderBytes
		if hasPending {
			if sess.ctx.Err() != nil {
				if r.tail.IsOverflowed(sess.subID) {
					recordOverflow()
				}
				return
			}
			rec := pendingRec
			pendingRec = wal.Record{}
			hasPending = false
			batch = append(batch, rec)
			batchBytes += replRecordHeaderBytes + len(rec.Payload)
		} else {
			select {
			case <-sess.ctx.Done():
				if r.tail.IsOverflowed(sess.subID) {
					recordOverflow()
				}
				return
			case rec, ok := <-liveCh:
				if !ok {
					if r.tail.IsOverflowed(sess.subID) {
						abortLiveStream(errCatchupLiveOverflow, catchupFailTailOverflow)
					}
					return
				}
				batch = append(batch, rec)
				batchBytes += replRecordHeaderBytes + len(rec.Payload)
			}
		}

		// Opportunistically drain additional queued records into one batch
		// while keeping the encoded wire frame strictly below MaxBulkFrameBytes.
	drainLoop:
		for len(batch) < defaultCatchupLiveBatchMax && batchBytes < maxCatchupLiveBatchBytes {
			select {
			case rec, ok := <-liveCh:
				if !ok {
					if r.tail.IsOverflowed(sess.subID) {
						abortLiveStream(errCatchupLiveOverflow, catchupFailTailOverflow)
						return
					}
					break drainLoop
				}
				recBytes := replRecordHeaderBytes + len(rec.Payload)
				if batchBytes+recBytes > maxCatchupLiveBatchBytes {
					// Keep this record for the next iteration so no mutation is
					// ever dropped or reordered while respecting the frame cap.
					pendingRec = rec
					hasPending = true
					break drainLoop
				}
				batch = append(batch, rec)
				batchBytes += recBytes
			default:
				break drainLoop
			}
		}
		r.tail.AckSubscriberRecords(sess.subID, batch)

		if r.cfg.Transport == nil || sess.followerAddr == "" {
			continue
		}

		leaderCommitted := r.store.CommittedLSN()
		if rep := r.Replicator(); rep != nil {
			if rc := rep.CommittedLSN(); rc > leaderCommitted {
				leaderCommitted = rc
			}
		}
		msg := CatchupLiveBatchMsg{
			ShardID:            r.shardID,
			SessionID:          sess.sessionID,
			Term:               sess.term,
			BaseTerm:           sess.streamBaseTerm,
			BaseLSN:            sess.streamBaseLSN,
			BasePrefixHash:     sess.streamBasePrefixHash,
			LeaderCommittedLSN: leaderCommitted,
			Records:            batch,
		}
		payload := EncodeCatchupLiveBatch(msg)
		sendStartMono := r.cfg.Clock.MonoNow()
		sess.beginLiveSend(sendStartMono, uint64(len(batch)))
		sess.liveSentLSN.Store(batch[len(batch)-1].LSN)
		callCtx, cancel := withClockTimeout(sess.ctx, r.cfg.Clock, r.catchupRPCTimeout())
		var (
			respID      uint8
			respPayload []byte
			err         error
		)
		if len(payload) > MaxSmallFrameBytes {
			respID, respPayload, err = r.cfg.Transport.CallBulk(callCtx, sess.followerAddr, MsgCatchupLiveBatch, payload)
		} else {
			respID, respPayload, err = r.cfg.Transport.Call(callCtx, sess.followerAddr, MsgCatchupLiveBatch, payload)
		}
		err = clockTimeoutErr(callCtx, sess.ctx, err)
		cancel()

		if err != nil {
			if sess.ctx.Err() != nil {
				if r.tail.IsOverflowed(sess.subID) {
					recordOverflow()
				}
				sess.endLiveSend()
				return
			}
			sess.endLiveSend()
			abortLiveStream(fmt.Errorf("%w: live stream send: %v", ErrCatchupAborted, err), catchupFailLiveStream)
			return
		}
		sess.endLiveSend()
		if respID != MsgCatchupLiveAck {
			abortLiveStream(ErrCatchupAborted, catchupFailLiveStream)
			return
		}
		ack, err := DecodeCatchupLiveAck(respPayload)
		if err != nil {
			abortLiveStream(err, catchupFailLiveStream)
			return
		}
		if !ack.OK {
			if ack.ErrMsg == catchupClosingReason {
				// Follower finished copying cold files and is switching to
				// replay/expanding mode; detach the live tail subscriber
				// immediately before exiting so subsequent primary writes
				// cannot overflow an unread channel during replay.
				// DetachSubscriber preserves any prior overflow mark so a real
				// earlier overflow is never masked.
				sess.markAllFilesServed(r.cfg.Clock.MonoNow())
				sess.stopLiveSubscription(r.tail)
				return
			}
			abortLiveStream(fmt.Errorf("%w: %s", ErrCatchupAborted, ack.ErrMsg), catchupFailLiveStream)
			return
		}
		var liveBytes uint64
		for i := range batch {
			liveBytes += uint64(len(batch[i].Payload))
		}
		r.cfg.metrics.recordCatchupStreamTX(liveBytes)
		nowMono := r.cfg.Clock.MonoNow()
		// a live batch ack only confirms receipt.  a follower can still
		// accept batches while its snapshot copy or replay has stopped.
		sendDur := nowMono - sendStartMono
		if sendDur > 0 && len(batch) > 0 {
			measuredInterval := r.computeCatchupPaceInterval(sendDur, uint64(len(batch)))
			sess.setLastLiveInterval(measuredInterval)
			if high, active := r.liveSubscriberPressure(sess.subID); active {
				sess.mu.Lock()
				if high {
					sess.healthyPacePasses = 0
					sess.liveHighBatches++
					shouldPace := sess.liveHighBatches >= catchupLivePaceAfterHighBatches
					sess.mu.Unlock()
					if shouldPace {
						r.activateCatchupSessionPacing(sess, measuredInterval)
					}
				} else {
					sess.liveHighBatches = 0
					sess.mu.Unlock()
				}
			}
		}
	}
}

func (r *Replica) abortCatchupSession(sessionID uint64, cause error) {
	r.catchupMu.Lock()
	sess, ok := r.catchupSessions[sessionID]
	if ok {
		delete(r.catchupSessions, sessionID)
		if sess.fullSession && (sess.startReady.Load() || sess.priorFullWipeRisk) && sess.followerID != "" {
			r.armFullSnapshotPostAbortHoldLocked(sess.followerID)
		}
		if isCatchupLiveOverflowErr(cause) || (!sess.skipLiveStream && r.tail != nil && r.tail.IsOverflowed(sess.subID)) {
			r.recordCatchupFailureLocked(sessionID, errCatchupLiveOverflow)
		} else if cause == ErrCatchupStalled {
			r.recordCatchupFailureLocked(sessionID, ErrCatchupStalled)
		}
	}
	r.catchupMu.Unlock()
	if ok {
		sess.closeAndUnpin(true, cause)
		r.clearCatchupSessionPacing(sessionID)
	}
}

func (r *Replica) abortCatchupSessionPtr(target *primaryCatchupSession, cause error) {
	if target == nil {
		return
	}
	sessionID := target.sessionID
	r.catchupMu.Lock()
	sess, ok := r.catchupSessions[sessionID]
	if ok && sess == target {
		delete(r.catchupSessions, sessionID)
		if sess.fullSession && (sess.startReady.Load() || sess.priorFullWipeRisk) && sess.followerID != "" {
			r.armFullSnapshotPostAbortHoldLocked(sess.followerID)
		}
		if isCatchupLiveOverflowErr(cause) || (!sess.skipLiveStream && r.tail != nil && r.tail.IsOverflowed(sess.subID)) {
			r.recordCatchupFailureLocked(sessionID, errCatchupLiveOverflow)
		} else if cause == ErrCatchupStalled {
			r.recordCatchupFailureLocked(sessionID, ErrCatchupStalled)
		}
	} else {
		ok = false
	}
	r.catchupMu.Unlock()
	if ok {
		sess.closeAndUnpin(true, cause)
		r.clearCatchupSessionPacing(sessionID)
	}
}

func (r *Replica) abortAllCatchupSessions(cause error) {
	r.catchupMu.Lock()
	sessions := make([]*primaryCatchupSession, 0, len(r.catchupSessions))
	var abortedFull *primaryCatchupSession
	for id, s := range r.catchupSessions {
		sessions = append(sessions, s)
		if s.fullSession && (s.startReady.Load() || s.priorFullWipeRisk) && s.followerID != "" {
			if abortedFull == nil || s.startOrder < abortedFull.startOrder {
				abortedFull = s
			}
		}
		delete(r.catchupSessions, id)
	}
	r.recentCatchupFailures = nil
	r.catchupFailureOrder = nil
	r.finishingCatchups = nil
	if v, ok := catchupWipeLimitStates.Load(r); ok {
		st := v.(*catchupWipeLimitState)
		preservePostAbort := st.holdReason == "recent_full_snapshot_abort" && r.cfg.Clock.MonoNow() < st.holdUntilMono
		st.emptyPeers = nil
		st.seenTerm = 0
		st.reportSeenTerm = 0
		st.hasReportReply = false
		st.lastReplyMono = 0
		if !preservePostAbort {
			st.holdUntilMono = 0
			st.holdReason = ""
			st.holdBy = ""
			st.holdSinceMS = 0
		}
	}
	if abortedFull != nil {
		r.armFullSnapshotPostAbortHoldLocked(abortedFull.followerID)
	}
	r.catchupMu.Unlock()

	for _, s := range sessions {
		s.closeAndUnpin(true, cause)
		r.clearCatchupSessionPacing(s.sessionID)
	}
}

// ActiveCatchupSessions returns the number of currently pinned catchup sessions
// on this primary replica.
func (r *Replica) ActiveCatchupSessions() int {
	r.catchupMu.Lock()
	defer r.catchupMu.Unlock()
	return len(r.catchupSessions)
}

// HandleCatchupBlockChunk serves a raw byte range from a pinned cold block
// file during catchup.
func (r *Replica) HandleCatchupBlockChunk(req CatchupChunkReqMsg) CatchupChunkRespMsg {
	return r.handleCatchupChunk(req, SnapshotFamilyBlock)
}

// HandleCatchupAuxChunk serves a raw byte range from a pinned secondary-family
// snapshot file during catchup.
func (r *Replica) HandleCatchupAuxChunk(req CatchupChunkReqMsg) CatchupChunkRespMsg {
	return r.handleCatchupChunk(req, SnapshotFamilyAux)
}

func (r *Replica) handleCatchupChunk(req CatchupChunkReqMsg, family SnapshotFileFamily) CatchupChunkRespMsg {
	if req.ShardID != r.shardID {
		return CatchupChunkRespMsg{
			ShardID:   r.shardID,
			SessionID: req.SessionID,
			OK:        false,
			ErrMsg:    fmt.Sprintf("wrong shard %d, expected %d", req.ShardID, r.shardID),
		}
	}
	if req.Length < 0 && (req.Length != catchupGapCheckLen || req.Filename != "") {
		return CatchupChunkRespMsg{
			ShardID:   r.shardID,
			SessionID: req.SessionID,
			OK:        false,
			ErrMsg:    fmt.Sprintf("%s: catchup chunk length %d", ErrInvalidMessage, req.Length),
		}
	}

	r.catchupMu.Lock()
	sess, ok := r.catchupSessions[req.SessionID]
	wasOverflowed := !ok && r.wasSessionOverflowedLocked(req.SessionID)
	r.catchupMu.Unlock()
	if !ok {
		errMsg := ErrCatchupAborted.Error()
		if wasOverflowed {
			errMsg = errCatchupLiveOverflow.Error()
		}
		return CatchupChunkRespMsg{
			ShardID:   r.shardID,
			SessionID: req.SessionID,
			OK:        false,
			ErrMsg:    errMsg,
		}
	}
	failChunkOverflow := func() CatchupChunkRespMsg {
		sess.markAborted(errCatchupLiveOverflow)
		r.recordCatchupLiveOverflowForPeer(sess)
		r.clearCatchupSessionPacing(sess.sessionID)
		if sess.failureRecorded.CompareAndSwap(false, true) {
			r.recordCatchupFailure(sess.isDeltaMode(), catchupRolePrimary, catchupFailTailOverflow)
		}
		if r.addBG() {
			go func() {
				defer r.bgWG.Done()
				r.abortCatchupSession(sess.sessionID, errCatchupLiveOverflow)
			}()
		}
		return CatchupChunkRespMsg{
			ShardID:   r.shardID,
			SessionID: req.SessionID,
			OK:        false,
			ErrMsg:    errCatchupLiveOverflow.Error(),
		}
	}
	if !sess.skipLiveStream && r.tail != nil && r.tail.IsOverflowed(sess.subID) {
		return failChunkOverflow()
	}
	if aborted, cause := sess.isAborted(); aborted {
		msg := ErrCatchupAborted.Error()
		if cause != nil {
			msg = cause.Error()
		}
		return CatchupChunkRespMsg{
			ShardID:   r.shardID,
			SessionID: req.SessionID,
			OK:        false,
			ErrMsg:    msg,
		}
	}

	if req.Filename == "" && req.Length <= 0 {
		if !sess.startReady.Load() || req.Offset < 0 {
			return CatchupChunkRespMsg{ShardID: r.shardID, SessionID: req.SessionID, ErrMsg: ErrCatchupAborted.Error()}
		}
		if req.Length == catchupGapCheckLen {
			return r.handleCatchupGapCheck(sess, req)
		}
		// Lightweight progress/install keepalive:
		//   - During WAL replay (once lastReplayLSN > snapLSN), refresh
		//     the watchdog only when the follower reports strictly advancing LSN
		//     progress so a wedged replay still trips ErrCatchupStalled.
		//   - During snapshot install (ResetFromSnapshot / idem.Restore), replay
		//     has not advanced past snapLSN yet; allow periodic heartbeats at
		//     Offset == snapLSN to keep the session alive while local disk
		//     recovery runs.
		nowMono := r.cfg.Clock.MonoNow()
		head := r.primaryCatchupHeadLSN()
		timeBudget := r.catchupRPCTimeout()
		sess.mu.Lock()
		if sess.closed || sess.aborted || !sess.progressAllowedLocked(uint64(req.Offset), head) {
			cause := sess.abortErr
			sess.mu.Unlock()
			msg := ErrCatchupAborted.Error()
			if cause != nil {
				msg = cause.Error()
			}
			return CatchupChunkRespMsg{
				ShardID:   r.shardID,
				SessionID: req.SessionID,
				OK:        false,
				ErrMsg:    msg,
			}
		}
		if req.Offset > sess.lastReplayLSN {
			prevLSN := uint64(max(sess.lastReplayLSN, 0))
			sess.lastReplayLSN = req.Offset
			sess.lastActivityMono = nowMono
			// a long replay pass that runs past the unpaced time budget with a
			// gap above CloseAt starts pacing now.  it does not wait for the
			// end of the pass.
			if !sess.pacingEnabled && sess.hasLiveReplayStart && timeBudget > 0 && nowMono-sess.liveReplayStartMono >= timeBudget {
				applied := uint64(req.Offset)
				if !r.catchupCanCloseLiveStream(applied, head) {
					var dt time.Duration
					if sess.hasPrevGap && nowMono > sess.prevProgressMono {
						dt = nowMono - sess.prevProgressMono
					}
					dRecs := applied - prevLSN
					if sess.hasPrevGap && applied > sess.prevProgressLSN {
						dRecs = applied - sess.prevProgressLSN
					}
					r.startCatchupPacingLocked(sess, nowMono, max(r.computeCatchupPaceInterval(dt, dRecs), sess.minPaceInterval))
				}
			}
		} else if sess.delta == nil && !sess.hasLiveReplayStart && req.Offset == int64(sess.snapLSN) && sess.lastReplayLSN <= int64(sess.snapLSN) {
			sess.lastReplayLSN = req.Offset
			sess.lastActivityMono = nowMono
		}
		if r.catchupPacingExpiredLocked(sess, nowMono) {
			r.expireCatchupPacingLocked(sess)
		}
		aborted := sess.aborted
		sess.mu.Unlock()
		if aborted {
			return CatchupChunkRespMsg{
				ShardID:   r.shardID,
				SessionID: req.SessionID,
				OK:        false,
				ErrMsg:    errCatchupPacingBudget.Error(),
			}
		}
		return CatchupChunkRespMsg{
			ShardID:   r.shardID,
			SessionID: req.SessionID,
			OK:        true,
			EOF:       true,
		}
	}

	sess.mu.Lock()
	var fileSize int64
	var allowed bool
	if family == SnapshotFamilyAux {
		fileSize, allowed = sess.allowedAux[req.Filename]
	} else {
		fileSize, allowed = sess.allowedBlocks[req.Filename]
	}
	pinID := sess.pinID
	if allowed && req.Offset >= 0 && req.Offset < fileSize {
		sess.lastActivityMono = r.cfg.Clock.MonoNow()
	}
	sess.mu.Unlock()

	if !allowed {
		return CatchupChunkRespMsg{
			ShardID:   r.shardID,
			SessionID: req.SessionID,
			OK:        false,
			ErrMsg:    fmt.Sprintf("file %q not part of pinned snapshot", req.Filename),
		}
	}

	length := int(req.Length)
	if length <= 0 {
		length = DefaultCatchupChunkBytes
	}
	if length > maxCatchupChunkBytes {
		length = maxCatchupChunkBytes
	}
	if req.Offset < 0 || req.Offset >= fileSize {
		return CatchupChunkRespMsg{
			ShardID:   r.shardID,
			SessionID: req.SessionID,
			OK:        true,
			EOF:       true,
		}
	}
	rem := fileSize - req.Offset
	if int64(length) > rem {
		length = int(rem)
	}

	buf := make([]byte, length)
	n, err := r.snap.ReadSnapshotChunkForPin(pinID, family, req.Filename, req.Offset, buf)
	eof := errors.Is(err, io.EOF)
	if err != nil && !eof {
		return CatchupChunkRespMsg{
			ShardID:   r.shardID,
			SessionID: req.SessionID,
			OK:        false,
			ErrMsg:    err.Error(),
		}
	}
	if req.Offset+int64(n) >= fileSize {
		eof = true
	}
	if eof {
		fileKey := "b:" + req.Filename
		if family == SnapshotFamilyAux {
			fileKey = "a:" + req.Filename
		}
		sess.mu.Lock()
		if sess.servedFiles != nil {
			sess.servedFiles[fileKey] = true
			if len(sess.servedFiles) >= len(sess.allowedBlocks)+len(sess.allowedAux) {
				sess.allFilesServed = true
				sess.lastActivityMono = r.cfg.Clock.MonoNow()
			}
		}
		sess.mu.Unlock()
	}

	if n > 0 {
		r.cfg.metrics.recordCatchupStreamTX(uint64(n))
	}

	return CatchupChunkRespMsg{
		ShardID:   r.shardID,
		SessionID: req.SessionID,
		OK:        true,
		Data:      buf[:n],
		EOF:       eof,
	}
}

func (r *Replica) liveSubscriberPressure(subID uint64) (high, active bool) {
	if r.tail == nil {
		return false, false
	}
	queued, capacity, bytes, maxBytes, active := r.tail.SubscriberPressure(subID)
	return (capacity > 0 && queued*2 >= capacity) || (maxBytes > 0 && bytes*2 >= maxBytes), active
}

// handleCatchupGapCheck returns EOF when the follower can close the live
// stream and still read the remaining records from the tail.  if the copy
// used the pacing budget, replay must close the gap without delaying writes.
func (r *Replica) handleCatchupGapCheck(sess *primaryCatchupSession, req CatchupChunkReqMsg) CatchupChunkRespMsg {
	if sess.skipLiveStream {
		return CatchupChunkRespMsg{
			ShardID:   r.shardID,
			SessionID: req.SessionID,
			OK:        false,
			ErrMsg:    ErrCatchupAborted.Error(),
		}
	}
	// fail at once when the live tail subscriber of the session overflowed,
	// for example while a live batch RPC was stalled.  the follower then does
	// not wait for records that the tail dropped.
	if r.tail != nil && r.tail.IsOverflowed(sess.subID) {
		sess.mu.Lock()
		deltaMode := sess.deltaMode
		if !sess.aborted {
			sess.aborted = true
			sess.abortErr = errCatchupLiveOverflow
		}
		sess.mu.Unlock()
		r.recordCatchupLiveOverflowForPeer(sess)
		r.clearCatchupSessionPacing(sess.sessionID)
		if sess.failureRecorded.CompareAndSwap(false, true) {
			r.recordCatchupFailure(deltaMode, catchupRolePrimary, catchupFailTailOverflow)
		}
		if r.addBG() {
			go func() {
				defer r.bgWG.Done()
				r.abortCatchupSession(sess.sessionID, errCatchupLiveOverflow)
			}()
		}
		return CatchupChunkRespMsg{
			ShardID:   r.shardID,
			SessionID: req.SessionID,
			OK:        false,
			ErrMsg:    errCatchupLiveOverflow.Error(),
		}
	}

	nowMono := r.cfg.Clock.MonoNow()
	appliedLSN := uint64(max(req.Offset, 0))
	headLSN := r.primaryCatchupHeadLSN()
	var gap uint64
	if headLSN > appliedLSN {
		gap = headLSN - appliedLSN
	}
	canClose := r.catchupCanCloseLiveStream(appliedLSN, headLSN)

	highPressure, active := r.liveSubscriberPressure(sess.subID)
	sess.mu.Lock()
	d := sess.delta
	if sess.closed || sess.aborted || !sess.progressAllowedLocked(appliedLSN, headLSN) ||
		(d != nil && (!d.cached.EOF || appliedLSN < sess.snapLSN)) {
		cause := sess.abortErr
		sess.mu.Unlock()
		msg := ErrCatchupAborted.Error()
		if cause != nil {
			msg = cause.Error()
		}
		return CatchupChunkRespMsg{
			ShardID:   r.shardID,
			SessionID: req.SessionID,
			OK:        false,
			ErrMsg:    msg,
		}
	}

	if d != nil && canClose {
		d.closeLSN = appliedLSN
	}

	// only an applied LSN that moves forward, or the first report at snapLSN,
	// counts as activity.  a stalled follower then trips CatchupStallTimeout.
	if int64(appliedLSN) > sess.lastReplayLSN {
		sess.lastReplayLSN = int64(appliedLSN)
		sess.lastActivityMono = nowMono
	} else if !sess.hasPrevGap && appliedLSN == sess.snapLSN && sess.lastReplayLSN <= int64(sess.snapLSN) {
		sess.lastReplayLSN = int64(appliedLSN)
		sess.lastActivityMono = nowMono
	}

	if !sess.hasLiveReplayStart {
		if !sess.deltaMode && r.catchupPacingExpiredLocked(sess, nowMono) {
			r.expireCatchupPacingLocked(sess)
		}
		sess.hasLiveReplayStart = true
		sess.liveReplayStartMono = nowMono
		sess.allFilesServed = true
	}

	if sess.unpacedSnapshot {
		if !sess.hasPrevGap || gap < sess.bestGap {
			sess.bestGap = gap
			sess.lastGapShrinkMono = nowMono
		}
		sess.hasPrevGap = !canClose
	} else if !canClose {
		if !sess.hasPrevGap {
			// the first observation before the first replay pass.
			sess.hasPrevGap = true
			sess.prevGap = gap
			sess.prevProgressLSN = appliedLSN
			sess.prevProgressMono = nowMono
			sess.noShrinkPasses = 0
		} else if appliedLSN > sess.prevProgressLSN {
			// the follower replayed records since the previous pass.
			dRecs := appliedLSN - sess.prevProgressLSN
			dt := nowMono - sess.prevProgressMono
			sess.liveReplayPasses++
			if gap < sess.prevGap {
				sess.noShrinkPasses = 0
			} else {
				sess.noShrinkPasses++
			}
			sess.prevGap = gap
			sess.prevProgressLSN = appliedLSN
			sess.prevProgressMono = nowMono

			measuredInterval := r.computeCatchupPaceInterval(dt, dRecs)
			timeBudget := r.catchupRPCTimeout()
			budgetExpired := sess.liveReplayPasses >= catchupLiveReplayUnpacedPassBudget ||
				(timeBudget > 0 && nowMono-sess.liveReplayStartMono >= timeBudget)

			// the sender removes a batch from the queue before the follower
			// replies.  a short queue alone cannot show that the link recovered.
			liveInterval := sess.estimatedLiveIntervalLocked(nowMono, r.computeCatchupPaceInterval)
			recoveryInterval := max(measuredInterval, liveInterval)
			if sess.noShrinkPasses == 0 && recoveryInterval < sess.minPaceInterval && active && !highPressure {
				sess.healthyPacePasses++
				if sess.healthyPacePasses >= 2 {
					sess.minPaceInterval = max(recoveryInterval, sess.minPaceInterval/2)
					sess.healthyPacePasses = 0
				}
			} else {
				sess.healthyPacePasses = 0
			}
			if sess.pacingEnabled || sess.noShrinkPasses >= catchupLiveReplayPaceAfterNoShrink || budgetExpired {
				r.startCatchupPacingLocked(sess, nowMono, max(measuredInterval, sess.minPaceInterval))
			}
		} else {
			// the follower polls at the same LSN while it waits for live
			// records.  exclude that wait from the replay rate without
			// giving the stall watchdog a new activity time.  preserve
			// healthyPacePasses while the live subscriber is calm so starved
			// polls do not prevent pacing floor decay.
			if appliedLSN == sess.prevProgressLSN {
				sess.prevProgressMono = nowMono
			}
			if appliedLSN != sess.prevProgressLSN || !active || highPressure {
				sess.healthyPacePasses = 0
			}
		}
	}
	if !canClose && r.catchupPacingExpiredLocked(sess, nowMono) {
		r.expireCatchupPacingLocked(sess)
	}
	aborted := sess.aborted
	sess.mu.Unlock()
	if aborted {
		return CatchupChunkRespMsg{
			ShardID:   r.shardID,
			SessionID: req.SessionID,
			OK:        false,
			ErrMsg:    errCatchupPacingBudget.Error(),
		}
	}

	return CatchupChunkRespMsg{
		ShardID:   r.shardID,
		SessionID: req.SessionID,
		OK:        true,
		EOF:       canClose,
	}
}

// HandleCatchupDone finishes or aborts a catchup session on the primary,
// unpinning all cold blocks and aux spill segments and registering the caught
// up follower as an expanding peer in the Replicator.
func (r *Replica) HandleCatchupDone(req CatchupDoneReqMsg) CatchupDoneRespMsg {
	rejectDone := func(delta bool, reason, errMsg string, recordMetric bool) CatchupDoneRespMsg {
		if recordMetric {
			r.recordCatchupFailure(delta, catchupRolePrimary, reason)
		}
		if shouldLog, consecutive, suppressed := r.catchupWarns().doneReject.Fail(
			r.cfg.Clock.MonoNow(), r.cfg.Clock.Now(), errors.New(errMsg),
		); shouldLog {
			r.log().Warn("cluster: catchup done rejected",
				"shard_id", r.shardID,
				"shard_kind", shardKindNames[shardKindIndex(r.kind)],
				"node_id", r.nodeID,
				"follower_id", req.FollowerID,
				"session_id", req.SessionID,
				"reason", reason,
				"err", errMsg,
				"consecutive", consecutive,
				"suppressed", suppressed,
			)
		}
		return CatchupDoneRespMsg{
			ShardID:   r.shardID,
			SessionID: req.SessionID,
			OK:        false,
			ErrMsg:    errMsg,
		}
	}

	if req.ShardID != r.shardID {
		return rejectDone(false, catchupFailAborted, fmt.Sprintf("wrong shard %d, expected %d", req.ShardID, r.shardID), true)
	}

	r.catchupMu.Lock()
	sess, ok := r.catchupSessions[req.SessionID]
	wasOverflowed := !ok && r.wasSessionOverflowedLocked(req.SessionID)
	if ok && req.FollowerID != "" && sess.followerID != "" && req.FollowerID != sess.followerID {
		owner := sess.followerID
		r.catchupMu.Unlock()
		return rejectDone(sess.isDeltaMode(), catchupFailAborted,
			fmt.Sprintf("catchup session %d belongs to %s, not %s", req.SessionID, owner, req.FollowerID), true)
	}
	if ok && !req.Abort && !sess.startReady.Load() {
		r.catchupMu.Unlock()
		return rejectDone(sess.isDeltaMode(), catchupFailAborted, ErrCatchupAborted.Error(), true)
	}
	var sessFullSession, sessPriorFullRisk bool
	if ok {
		sessFullSession = sess.fullSession
		sessPriorFullRisk = sess.priorFullWipeRisk
		delete(r.catchupSessions, req.SessionID)
		if req.Abort && sessFullSession && (sess.startReady.Load() || sessPriorFullRisk) && sess.followerID != "" {
			r.armFullSnapshotPostAbortHoldLocked(sess.followerID)
		}
		if !req.Abort && sess.followerID != "" {
			if r.finishingCatchups == nil {
				r.finishingCatchups = make(map[string]*primaryCatchupSession)
			}
			r.finishingCatchups[sess.followerID] = sess
		}
	}
	r.catchupMu.Unlock()

	if !ok {
		r.clearCatchupSessionPacing(req.SessionID)
		if req.Abort {
			return CatchupDoneRespMsg{
				ShardID:   r.shardID,
				SessionID: req.SessionID,
				OK:        true,
				ErrMsg:    ErrCatchupAborted.Error(),
			}
		}
		if wasOverflowed {
			return rejectDone(false, catchupFailTailOverflow, errCatchupLiveOverflow.Error(), false)
		}
		return rejectDone(false, catchupFailAborted, ErrCatchupAborted.Error(), true)
	}

	pacingTransferred := false
	completedOK := false
	defer func() {
		if !pacingTransferred {
			r.clearCatchupSessionPacing(req.SessionID)
		}
		if !req.Abort && sess.followerID != "" {
			r.catchupMu.Lock()
			if r.finishingCatchups[sess.followerID] == sess {
				delete(r.finishingCatchups, sess.followerID)
			}
			if completedOK {
				if v, loaded := catchupWipeLimitStates.Load(r); loaded {
					st := v.(*catchupWipeLimitState)
					if st.holdReason == "recent_full_snapshot_abort" && st.holdBy == sess.followerID {
						st.holdUntilMono = 0
						st.holdReason = ""
						st.holdBy = ""
						st.holdSinceMS = 0
					}
				}
			} else if sessFullSession && (sess.startReady.Load() || sessPriorFullRisk) {
				r.armFullSnapshotPostAbortHoldLocked(sess.followerID)
			}
			r.catchupMu.Unlock()
		}
	}()

	delta := sess.isDeltaMode()
	var stream *catchupDeltaStream
	if !req.Abort {
		head := r.primaryCatchupHeadLSN()
		sess.mu.Lock()
		stream = sess.delta
		incomplete := !sess.progressAllowedLocked(req.AppliedLSN, head) ||
			(stream != nil && (stream.closeLSN == 0 || req.AppliedLSN < stream.closeLSN || req.FollowerID != sess.followerID))
		sess.mu.Unlock()
		if incomplete {
			sess.closeAndUnpin(true, ErrCatchupAborted)
			return rejectDone(delta, catchupFailAborted, ErrCatchupAborted.Error(), true)
		}
	}
	if sess.skipLiveStream {
		sess.closeAndUnpin(true, nil)
		if req.Abort {
			return CatchupDoneRespMsg{
				ShardID:   r.shardID,
				SessionID: req.SessionID,
				OK:        true,
			}
		}
		return rejectDone(delta, catchupFailAborted, ErrCatchupAborted.Error(), true)
	}
	// Detach the live tail subscriber BEFORE checking IsOverflowed so no
	// concurrent write can overflow the subscriber between the check and
	// closeAndUnpin's unsubscribe (DetachSubscriber preserves any prior
	// overflow mark).
	sess.stopLiveSubscription(r.tail)
	overflowDetected := false
	if !req.Abort && r.tail.IsOverflowed(sess.subID) {
		overflowDetected = true
		sess.markAborted(errCatchupLiveOverflow)
		r.recordCatchupLiveOverflowForPeer(sess)
	}
	sess.closeAndUnpin(req.Abort, nil)

	if req.Abort {
		return CatchupDoneRespMsg{
			ShardID:   r.shardID,
			SessionID: req.SessionID,
			OK:        true,
		}
	}
	// Check abort state AFTER closeAndUnpin has waited for runCatchupLiveStream
	// to exit so synchronous abort marks from live-stream overflow or send
	// errors are always visible before returning OK: true.
	sess.mu.Lock()
	abortedBefore := sess.aborted
	cause := sess.abortErr
	sess.mu.Unlock()
	if abortedBefore {
		msg := ErrCatchupAborted.Error()
		if cause != nil {
			msg = cause.Error()
		}
		reason := catchupFailAborted
		if overflowDetected || isCatchupLiveOverflowErr(cause) {
			reason = catchupFailTailOverflow
		} else if errors.Is(cause, ErrCatchupStalled) {
			reason = catchupFailStallTimeout
		}
		recordMetric := sess.failureRecorded.CompareAndSwap(false, true)
		return rejectDone(delta, reason, msg, recordMetric)
	}

	// reserve registration after the live sender exits.  a newer session
	// can finish during that wait and its acknowledgement must survive.
	if sess.followerID != "" {
		r.catchupMu.Lock()
		if r.finishingCatchups[sess.followerID] != sess {
			r.catchupMu.Unlock()
			return rejectDone(delta, catchupFailAborted, ErrCatchupAborted.Error(), true)
		}
		sess.registering = true
		r.catchupMu.Unlock()
	}

	ps := r.primarySnap.Load()
	if ps == nil || ps.mode != ModePrimary || ps.replicator == nil || ps.term != sess.term {
		return rejectDone(delta, catchupFailAborted, ErrNotPrimary.Error(), true)
	}
	// the term or WAL can change while closeAndUnpin waits for the live
	// sender.  an old session cannot register a follower on the new primary.
	if stream != nil && r.deltaSessionError(sess, stream) != nil {
		return rejectDone(delta, catchupFailAborted, ErrCatchupAborted.Error(), true)
	}
	rep := ps.replicator
	curTerm := ps.term
	localReplicas := ps.replicas
	followerID := req.FollowerID
	if followerID == "" {
		followerID = sess.followerID
	}
	if followerID != "" {
		isMember := len(localReplicas) == 0 || slices.Contains(localReplicas, followerID)
		alreadyInSync := slices.Contains(ps.inSync, followerID)
		if r.cfg.Coordinator != nil {
			if curTbl := r.cfg.Coordinator.Table(); curTbl != nil {
				if row, has := curTbl.Shard(r.shardID); has && row.Term == curTerm && row.Primary == r.nodeID {
					rep.UpdateMembers(row.Epoch, row.Term, row.Replicas, row.InSync, row.Expanding)
					isMember = slices.Contains(row.Replicas, followerID)
					alreadyInSync = slices.Contains(row.InSync, followerID)
				} else {
					isMember = false
					alreadyInSync = false
				}
			}
		}
		if !isMember {
			return rejectDone(delta, catchupFailAborted, ErrCatchupAborted.Error(), true)
		}
		if alreadyInSync {
			// Follower is already in InSync: clear session pacing immediately
			// instead of transferring to pacingExpanding (no further promotion
			// to InSync will fire to clear an expanding entry).
			rep.ClearCatchupSessionPacing(req.SessionID)
			rep.clearPeerPacingAndRetry(followerID, true, false)
			pacingTransferred = true
		} else {
			// move the session pacing to the expanding follower before
			// RegisterExpanding.  an UpdateMembers that puts the follower in
			// InSync right after it then finds the pacing and ends it.
			rep.TransferSessionPacingToExpanding(req.SessionID, followerID, r.catchupRPCTimeout())
			pacingTransferred = true
		}
		if !rep.RegisterExpanding(followerID, req.FollowerBootID, req.AppliedLSN+1) {
			rep.ClearExpandingPacing(followerID)
			return rejectDone(delta, catchupFailAborted, ErrNotPrimary.Error(), true)
		}
	}

	completedOK = true
	r.catchupWarns().doneReject.Succeed()
	return CatchupDoneRespMsg{
		ShardID:   r.shardID,
		SessionID: req.SessionID,
		OK:        true,
	}
}

// HandleCatchupLiveBatch handles an inbound Stream 0 live mutation batch on a
// catching-up follower, writing records durably into the isolated catchup.wal
// without touching the node's shared WAL.
func (r *Replica) HandleCatchupLiveBatch(msg CatchupLiveBatchMsg) CatchupLiveAckMsg {
	if msg.ShardID != r.shardID {
		return CatchupLiveAckMsg{
			ShardID:   r.shardID,
			SessionID: msg.SessionID,
			OK:        false,
			ErrMsg:    fmt.Sprintf("wrong shard %d, expected %d", msg.ShardID, r.shardID),
		}
	}

	r.catchupRecvMu.Lock()
	recv := r.catchupRecv
	r.catchupRecvMu.Unlock()

	if recv == nil || recv.sessionID != msg.SessionID {
		return CatchupLiveAckMsg{
			ShardID:   r.shardID,
			SessionID: msg.SessionID,
			OK:        false,
			ErrMsg:    catchupClosingReason,
		}
	}

	recv.mu.Lock()
	defer recv.mu.Unlock()
	if recv.closing {
		return CatchupLiveAckMsg{
			ShardID:   r.shardID,
			SessionID: msg.SessionID,
			OK:        false,
			ErrMsg:    catchupClosingReason,
		}
	}
	if recv.err != nil {
		return CatchupLiveAckMsg{
			ShardID:   r.shardID,
			SessionID: msg.SessionID,
			OK:        false,
			ErrMsg:    recv.err.Error(),
		}
	}

	if len(msg.Records) == 0 {
		if msg.LeaderCommittedLSN > recv.leaderCommittedLSN {
			recv.leaderCommittedLSN = msg.LeaderCommittedLSN
		}
		return CatchupLiveAckMsg{
			ShardID:   r.shardID,
			SessionID: msg.SessionID,
			OK:        true,
			LastLSN:   recv.lastLSN,
		}
	}

	if err := validateReplicatedRecordHashes(msg.Records); err != nil {
		recv.err = err
		recv.signalLocked()
		return CatchupLiveAckMsg{
			ShardID:   r.shardID,
			SessionID: msg.SessionID,
			OK:        false,
			ErrMsg:    err.Error(),
		}
	}

	if msg.LeaderCommittedLSN > recv.leaderCommittedLSN {
		recv.leaderCommittedLSN = msg.LeaderCommittedLSN
	}

	if !recv.initialized {
		if err := recv.catchupWAL.AppendShardReset(r.shardID, msg.BaseTerm, msg.BaseLSN, msg.BasePrefixHash); err != nil {
			recv.err = err
			recv.signalLocked()
			return CatchupLiveAckMsg{
				ShardID:   r.shardID,
				SessionID: msg.SessionID,
				OK:        false,
				ErrMsg:    err.Error(),
			}
		}
		recv.lastLSN = msg.BaseLSN
		recv.initialized = true
	}

	// Skip any duplicate records if retried.
	start := 0
	for start < len(msg.Records) && msg.Records[start].LSN <= recv.lastLSN {
		start++
	}
	if start < len(msg.Records) {
		toWrite := msg.Records[start:]
		if _, err := recv.catchupWAL.AppendBatch(toWrite); err != nil {
			recv.err = err
			recv.signalLocked()
			return CatchupLiveAckMsg{
				ShardID:   r.shardID,
				SessionID: msg.SessionID,
				OK:        false,
				ErrMsg:    err.Error(),
			}
		}
		recv.lastLSN = toWrite[len(toWrite)-1].LSN
		var liveBytes uint64
		for i := range toWrite {
			liveBytes += uint64(len(toWrite[i].Payload))
		}
		r.cfg.metrics.recordCatchupStreamRX(liveBytes)
		recv.signalLocked()
	}

	return CatchupLiveAckMsg{
		ShardID:   r.shardID,
		SessionID: msg.SessionID,
		OK:        true,
		LastLSN:   recv.lastLSN,
	}
}

// RunCatchup executes catchup on a follower, preferring fast WAL-index delta
// rejoin when the follower's local WAL prefix matches the primary and falling
// back to the non-blocking cold snapshot transfer otherwise.
func (r *Replica) RunCatchup(ctx context.Context, primaryAddr string, catchupFS sys.FileStore) error {
	return r.runCatchup(ctx, primaryAddr, catchupFS, false)
}

// RunFullCatchup executes a full cold snapshot transfer on a follower,
// bypassing fast WAL delta rejoin.
func (r *Replica) RunFullCatchup(ctx context.Context, primaryAddr string, catchupFS sys.FileStore) error {
	return r.runCatchup(ctx, primaryAddr, catchupFS, true)
}

func (r *Replica) runCatchup(ctx context.Context, primaryAddr string, catchupFS sys.FileStore, forceFull bool) (retErr error) {
	if r.cfg.Transport == nil {
		return errors.New("cluster: catchup requires transport")
	}
	if catchupFS == nil {
		return errors.New("cluster: catchup requires isolated catchup FileStore")
	}

	var (
		transferStarted  bool
		isDeltaTransfer  bool
		failReason       string
		transferredBytes atomic.Int64
	)
	defer func() {
		if retErr == nil {
			return
		}
		reason := failReason
		if ctx.Err() != nil && errors.Is(retErr, context.Canceled) {
			reason = catchupFailCanceled
		} else if reason == "" {
			switch {
			case errors.Is(retErr, context.Canceled):
				reason = catchupFailCanceled
			case isCatchupLiveOverflowErr(retErr):
				reason = catchupFailTailOverflow
			case errors.Is(retErr, context.DeadlineExceeded), errors.Is(retErr, ErrCatchupStalled):
				reason = catchupFailStallTimeout
			case errors.Is(retErr, ErrCatchupAborted):
				reason = catchupFailAborted
			default:
				reason = catchupFailOther
			}
		}
		r.recordCatchupFailure(isDeltaTransfer, catchupRoleFollower, reason)
	}()

	// wait for a slot before evCatchupBegin so the follower can still
	// accept batches and the primary has no session to time out.
	if sem := r.cfg.CatchupSem; sem != nil {
		if err := ctx.Err(); err != nil {
			return err
		}
		select {
		case <-r.evStopCh:
			return ErrReplicaClosed
		default:
		}
		select {
		case sem <- struct{}{}:
			defer func() { <-sem }()
		case <-ctx.Done():
			return ctx.Err()
		case <-r.evStopCh:
			return ErrReplicaClosed
		}
	}

	catchupStartMono := r.cfg.Clock.MonoNow()

	catchupCtx, catchupCancel := context.WithCancel(ctx)
	catchupDone := make(chan struct{})

	beginCh := make(chan catchupBeginReply, 1)
	if !r.sendEvent(catchupCtx, evCatchupBegin{cancel: catchupCancel, doneCh: catchupDone, replyCh: beginCh}) {
		catchupCancel()
		close(catchupDone)
		if catchupCtx.Err() != nil {
			return catchupCtx.Err()
		}
		return ErrReplicaClosed
	}
	// the event loop can accept the begin event after ctx ends.  every exit
	// from here on posts evCatchupFinish, or the loop keeps catchupStarting
	// set and refuses every batch and every later catchup.
	var doneWaitCh chan struct{}
	defer func() {
		catchupCancel()
		finCh := make(chan error, 1)
		if r.postEvent(evCatchupFinish{
			doneCh:  catchupDone,
			waitCh:  doneWaitCh,
			success: false,
			replyCh: finCh,
		}) {
			select {
			case finErr := <-finCh:
				_ = finErr
			case <-r.evStopCh:
			}
		}
		close(catchupDone)
	}()
	var beginRes catchupBeginReply
	select {
	case beginRes = <-beginCh:
	case <-r.evStopCh:
		return ErrReplicaClosed
	case <-catchupCtx.Done():
		return catchupCtx.Err()
	}
	if beginRes.err != nil {
		return beginRes.err
	}
	// Actor.TaskEnd runs after the last store write of the catchup and before
	// the deferred evCatchupFinish frees the task slot.
	r.emitActorTask("Actor.TaskStart", "catchup", 0)
	defer r.emitActorTask("Actor.TaskEnd", "catchup", 0)
	epoch := beginRes.epoch
	term := beginRes.term
	r.waitBatchesOutside()

	// Start from a clean isolated catchup directory.
	_ = wipeFileStore(catchupFS)

	// Open the ephemeral catchup WAL with sync disabled: it is wiped on abort
	// and wiped immediately after replay into the real durable node WAL, so
	// per-batch fsync adds pure latency and amplifies Stream 0 backpressure.
	catchupWAL, err := wal.Open(catchupFS,
		wal.WithClock(r.cfg.Clock),
		wal.WithLogger(r.logger),
		wal.WithPerShardLSN(true),
		wal.WithDisableSync(true),
	)
	if err != nil {
		return fmt.Errorf("cluster: open catchup wal: %w", err)
	}

	sessionID := r.nextUniqueCatchupSessionID(r.nodeID)
	recv := &followerCatchupReceiver{
		sessionID:  sessionID,
		shardID:    r.shardID,
		catchupWAL: catchupWAL,
		notifyCh:   make(chan struct{}),
	}
	r.catchupRecvMu.Lock()
	r.catchupRecv = recv
	r.catchupRecvMu.Unlock()

	startedOnPrimary := false
	installStarted := false
	installDone := false
	completed := false
	walClosed := false

	defer func() {
		if transferStarted && r.cfg.metrics != nil {
			durMS := max((r.cfg.Clock.MonoNow() - catchupStartMono).Milliseconds(), 0)
			res := resOK
			if !completed {
				if errors.Is(retErr, ErrCatchupAborted) || errors.Is(retErr, context.Canceled) {
					res = resAborted
				} else {
					res = resErr
				}
			}
			r.cfg.metrics.recordCatchupComplete(isDeltaTransfer, res, transferredBytes.Load(), durMS)
		}
		if installStarted && !installDone {
			r.snap.AbortSnapshotInstall()
		}

		r.catchupRecvMu.Lock()
		if r.catchupRecv == recv {
			r.catchupRecv = nil
		}
		r.catchupRecvMu.Unlock()

		recv.mu.Lock()
		recv.closing = true
		recv.signalLocked()
		recv.mu.Unlock()

		if !walClosed {
			_ = catchupWAL.Close()
		}
		_ = wipeFileStore(catchupFS)

		if !completed {
			if startedOnPrimary && r.stopCtx.Err() == nil {
				sendAbort := func() {
					abortTimeout := min(r.cfg.CatchupStallTimeout, 2*time.Second)
					if abortTimeout <= 0 {
						abortTimeout = 2 * time.Second
					}
					abortCtx, cancel := withClockTimeout(r.stopCtx, r.cfg.Clock, abortTimeout)
					_, _, _ = r.cfg.Transport.Call(abortCtx, primaryAddr, MsgCatchupDoneReq, EncodeCatchupDoneReq(CatchupDoneReqMsg{
						ShardID:        r.shardID,
						SessionID:      sessionID,
						FollowerID:     r.nodeID,
						FollowerBootID: r.cfg.BootID,
						Abort:          true,
					}))
					cancel()
				}
				if ctx.Err() == nil && catchupCtx.Err() != nil {
					if r.addBG() {
						go func() {
							defer r.bgWG.Done()
							sendAbort()
						}()
					}
				} else {
					sendAbort()
				}
			}
		}
	}()

	sim.BuggifyYield("replica.catchup.before_start_rpc")
	needsFull := forceFull ||
		(r.snap != nil && r.snap.NeedsCatchup()) ||
		(r.idem != nil && r.idem.NeedsCatchup()) ||
		r.follower.HasFatalDivergence() ||
		r.storeUnhealthy() != nil
	var localTerm, localLSN, localHash uint64
	if !needsFull {
		stTerm, stDur, stStaged, stHash := r.store.WALState()
		stApplied := r.store.AppliedLSN()
		stComm := r.store.CommittedLSN()
		// Allow delta catchup whenever the durable WAL tip is intact and not
		// behind applied/committed watermarks. After a restart under load,
		// CommittedLSN/AppliedLSN may trail DurableLSN by uncommitted records
		// already recovered into WAL/overlay; primary verifies the exact
		// (term, lsn, prefixHash) anchor and falls back to full snapshot on
		// any divergence.
		if stDur > 0 && stDur == stStaged && stApplied <= stDur && stComm <= stDur && stHash != 0 {
			localTerm = stTerm
			localLSN = stDur
			localHash = stHash
		}
	}
	// the follower can still have an older table.  only a newer local
	// term rules out the primary term from the last start reply.
	if term > r.deltaStall.term || !r.deltaStall.samePrefix(primaryAddr, localLSN, localHash) {
		r.deltaStall = deltaStall{}
	} else if r.deltaStall.repeated {
		needsFull = true
		localTerm, localLSN, localHash = 0, 0, 0
		r.cfg.metrics.recordDeltaFallback("stalled")
	}
	isDeltaTransfer = !needsFull && localLSN > 0 && localHash != 0
	// Delta attempts already advertise local data via LocalLSN > 0 and
	// LocalPrefixHash != 0 (recognized by HandleCatchupStart if the delta falls
	// back to full snapshot); only emit the HasLocalData TLV extension on
	// non-delta requests so delta-stream wire frames keep their exact 5-byte
	// legacy extension length.
	startPayload := EncodeCatchupStartReq(CatchupStartReqMsg{
		ShardID:             r.shardID,
		Epoch:               epoch,
		Term:                term,
		SessionID:           sessionID,
		FollowerID:          r.nodeID,
		FollowerAddr:        r.cfg.SelfAddr,
		LocalTerm:           localTerm,
		LocalLSN:            localLSN,
		LocalPrefixHash:     localHash,
		NeedsFullSnapshot:   needsFull,
		SupportsDeltaStream: isDeltaTransfer,
		HasLocalData:        !isDeltaTransfer && r.HasLocalData(),
	})
	// match armCatchupWatchdog's wider 4x replayTimeout for MsgCatchupStartReq
	// so legitimate dirty-run FlushForSnapshot or 36 MiB WAL delta scans do not
	// falsely time out at a single per-chunk CatchupStallTimeout window.
	startCtx, cancelStart := withClockTimeout(catchupCtx, r.cfg.Clock, 4*r.catchupRPCTimeout())
	respID, respPayload, releaseResp, err := callBulkPooled(startCtx, r.cfg.Transport, primaryAddr, MsgCatchupStartReq, startPayload)
	err = clockTimeoutErr(startCtx, catchupCtx, err)
	// a single disk read can outlast the start RPC.  the primary can
	// return a rejection when the deadline cancels its anchor scan.
	startTimedOut := isDeltaTransfer && catchupCtx.Err() == nil &&
		(errors.Is(err, context.DeadlineExceeded) || errors.Is(context.Cause(startCtx), context.DeadlineExceeded))
	cancelStart()
	if err != nil {
		if startTimedOut {
			r.deltaStall.record(primaryAddr, max(term, r.deltaStall.term), localLSN, localHash)
		}
		failReason = catchupFailStartRPC
		return fmt.Errorf("cluster: catchup start rpc: %w", err)
	}
	if respID != MsgCatchupStartResp {
		releaseResp()
		failReason = catchupFailStartRPC
		return fmt.Errorf("%w: unexpected catchup start response id %d", ErrInvalidMessage, respID)
	}
	startResp, err := DecodeCatchupStartResp(respPayload)
	releaseResp()
	if err != nil {
		failReason = catchupFailStartRPC
		return err
	}
	if !startResp.OK {
		if startTimedOut {
			r.deltaStall.record(primaryAddr, max(term, r.deltaStall.term), localLSN, localHash)
		}
		failReason = catchupFailStartRejected
		return fmt.Errorf("%w: %s", ErrCatchupAborted, startResp.ErrMsg)
	}
	startedOnPrimary = true
	if startResp.DeltaStream && (!isDeltaTransfer || !startResp.DeltaMode || startResp.ShardID != r.shardID ||
		startResp.SessionID != sessionID || startResp.Term < term || startResp.SnapLSN <= localLSN ||
		startResp.PrefixHash == 0 || len(startResp.DeltaRecords) != 0 || len(startResp.ColdBlocks)+len(startResp.AuxSegments) != 0) {
		return fmt.Errorf("%w: invalid delta stream start", ErrInvalidMessage)
	}
	if startResp.DeltaMode && !startResp.DeltaStream && len(startResp.DeltaRecords) == 0 &&
		(startResp.SnapLSN != localLSN || startResp.PrefixHash != localHash) {
		return fmt.Errorf("%w: empty delta does not match local prefix", ErrInvalidMessage)
	}
	transferStarted = true
	if !startResp.DeltaStream {
		r.deltaStall = deltaStall{}
	}
	isDeltaTransfer = startResp.DeltaMode
	r.cfg.metrics.recordCatchupStart(isDeltaTransfer)
	if startResp.DeltaMode {
		var deltaBytes int64
		for i := range startResp.DeltaRecords {
			deltaBytes += int64(len(startResp.DeltaRecords[i].Payload))
		}
		if deltaBytes > 0 {
			transferredBytes.Add(deltaBytes)
			r.cfg.metrics.recordCatchupStreamRX(uint64(deltaBytes))
		}
	}

	enterCh := make(chan error, 1)
	if !r.sendEvent(catchupCtx, evCatchupEnterMode{doneCh: catchupDone, replyCh: enterCh}) {
		if catchupCtx.Err() != nil {
			return catchupCtx.Err()
		}
		return ErrCatchupAborted
	}
	select {
	case enterErr := <-enterCh:
		if enterErr != nil {
			return enterErr
		}
	case <-r.evStopCh:
		return ErrReplicaClosed
	case <-catchupCtx.Done():
		return catchupCtx.Err()
	}

	replayKeepalive := func(progressLSN uint64) error {
		return r.sendCatchupReplayKeepalive(catchupCtx, primaryAddr, startResp.SessionID, progressLSN)
	}

	sim.BuggifyYield("replica.catchup.before_install")
	// Apply fast WAL delta records directly when matched, or copy raw cold
	// blocks and aux spill segments in parallel / restore the idempotency snapshot.
	if startResp.DeltaMode {
		if err := catchupCtx.Err(); err != nil {
			return err
		}
		if err := validateReplicatedRecordHashes(startResp.DeltaRecords); err != nil {
			r.follower.SetNeedsCatchup(true)
			failReason = catchupFailReplay
			return fmt.Errorf("cluster: apply catchup delta records: %w", err)
		}
		if startResp.DeltaStream {
			// an interrupted transfer leaves a verified prefix.  keep the
			// follower fenced for retry without forcing a snapshot.
			r.follower.MarkStalled()
		}
		_, fencedLSN, fencedHash, fenceErr := r.store.Fence()
		r.recordFence("catchup")
		if fenceErr != nil {
			r.follower.SetNeedsCatchup(true)
			return fmt.Errorf("cluster: fence before delta: %w", fenceErr)
		}
		if startResp.DeltaStream {
			if fencedLSN != localLSN || fencedHash != localHash {
				return ErrCatchupAborted
			}
			if err := r.applyDeltaStream(catchupCtx, primaryAddr, startResp, localTerm, localLSN, localHash, replayKeepalive, &transferredBytes); err != nil {
				// after the drain and single-record retry, the next pull
				// would send the same record to the same staging budget.
				if oe, ok := asOverloadError(err); ok && oe.Reason == shard.OverloadOverlayBudget {
					r.cfg.metrics.recordDeltaFallback("staging_limit")
					r.follower.SetNeedsCatchup(true)
				} else if isDeltaFatalDivergenceErr(err) || errors.Is(err, ErrInvalidMessage) ||
					errors.Is(err, errCatchupDeltaUnavailable) || r.storeUnhealthy() != nil {
					r.follower.SetNeedsCatchup(true)
				}
				if isCatchupLiveOverflowErr(err) {
					failReason = catchupFailTailOverflow
				} else {
					failReason = catchupFailReplay
				}
				return fmt.Errorf("cluster: stream catchup delta: %w", err)
			}
		} else if len(startResp.DeltaRecords) == 0 {
			if err := r.store.ApplyReplicatedWithCommit(nil, startResp.SnapLSN); err != nil {
				r.follower.SetNeedsCatchup(true)
				failReason = catchupFailReplay
				return fmt.Errorf("cluster: apply catchup delta commit: %w", err)
			}
		} else {
			batcher := newCatchupReplayBatcher(r, catchupCtx, startResp.SnapLSN, replayKeepalive)
			for i := range startResp.DeltaRecords {
				if err := batcher.Add(startResp.DeltaRecords[i]); err != nil {
					r.follower.SetNeedsCatchup(true)
					failReason = catchupFailReplay
					return fmt.Errorf("cluster: apply catchup delta records: %w", err)
				}
			}
			if err := batcher.Flush(); err != nil {
				r.follower.SetNeedsCatchup(true)
				failReason = catchupFailReplay
				return fmt.Errorf("cluster: apply catchup delta records: %w", err)
			}
		}
		if commitTo := min(startResp.SnapLSN, r.store.AppliedLSN()); commitTo > r.store.CommittedLSN() {
			r.store.SetCommittedLSN(commitTo)
		}
	} else if r.snap != nil {
		// the check is before the wipe, so a refused snapshot leaves the
		// local files as they were.
		tag := r.snap.SnapshotEngineTag()
		acceptsEngineTag := func(remoteTag string) bool {
			if acceptor, ok := r.snap.(SnapshotEngineTagAcceptor); ok {
				return acceptor.AcceptsSnapshotEngineTag(remoteTag)
			}
			return remoteTag == tag
		}
		if !acceptsEngineTag(startResp.EngineTag) {
			failReason = catchupFailInstall
			return fmt.Errorf("%w: primary sent %q, local store is %q", ErrSnapshotEngineMismatch, startResp.EngineTag, tag)
		}
		r.follower.SetNeedsCatchup(true)
		_, _, _, _ = r.store.Fence()
		r.recordFence("catchup")
		var (
			hadKept        bool
			beforeStageGen uint64
		)
		if rt := r.storeRuntime(); rt != nil {
			hadKept = rt.KeptData() != nil
			beforeStageGen = rt.StageGen()
		}
		wasWiped := r.setLocalDataWiped(true)
		if err := r.snap.WipeForInstall(); err != nil {
			if !wasWiped && r.wipeFailedBeforeDestruction(err, hadKept, beforeStageGen) {
				r.setLocalDataWiped(false)
			}
			failReason = catchupFailInstall
			return fmt.Errorf("cluster: wipe cold/aux for install: %w", err)
		}
		installStarted = true

		var reuseCache *catchupReuseCache
		if reusableStore, ok := r.snap.(ReusableSnapshotStore); ok && startResp.SnapshotInstanceID != 0 {
			reuseCache = &catchupReuseCache{
				store:      reusableStore,
				instanceID: startResp.SnapshotInstanceID,
				finalized:  make(map[catchupReuseKey]catchupReuseEntry),
			}
		}

		abortRemoteSession := func(sid uint64) {
			if sid == 0 || r.stopCtx.Err() != nil {
				return
			}
			send := func() {
				abortTimeout := min(r.cfg.CatchupStallTimeout, 2*time.Second)
				if abortTimeout <= 0 {
					abortTimeout = 2 * time.Second
				}
				abortCtx, cancel := withClockTimeout(r.stopCtx, r.cfg.Clock, abortTimeout)
				_, _, _ = r.cfg.Transport.Call(abortCtx, primaryAddr, MsgCatchupDoneReq, EncodeCatchupDoneReq(CatchupDoneReqMsg{
					ShardID:        r.shardID,
					SessionID:      sid,
					FollowerID:     r.nodeID,
					FollowerBootID: r.cfg.BootID,
					Abort:          true,
				}))
				cancel()
			}
			if ctx.Err() == nil && catchupCtx.Err() != nil {
				if r.addBG() {
					go func() {
						defer r.bgWG.Done()
						send()
					}()
				}
				return
			}
			send()
		}

		startRoundSession := func(sid uint64, skipLive, pacePrewarm bool) (CatchupStartRespMsg, error) {
			reqPayload := EncodeCatchupStartReq(CatchupStartReqMsg{
				ShardID:           r.shardID,
				Epoch:             epoch,
				Term:              term,
				SessionID:         sid,
				FollowerID:        r.nodeID,
				FollowerAddr:      r.cfg.SelfAddr,
				NeedsFullSnapshot: true,
				SkipLiveStream:    skipLive,
				PacePrewarm:       pacePrewarm,
				HasLocalData:      false,
			})
			roundCtx, cancelRound := withClockTimeout(catchupCtx, r.cfg.Clock, 4*r.catchupRPCTimeout())
			rID, rPayload, relResp, rpcErr := callBulkPooled(roundCtx, r.cfg.Transport, primaryAddr, MsgCatchupStartReq, reqPayload)
			rpcErr = clockTimeoutErr(roundCtx, catchupCtx, rpcErr)
			cancelRound()
			if rpcErr != nil {
				return CatchupStartRespMsg{}, fmt.Errorf("cluster: catchup start rpc: %w", rpcErr)
			}
			if rID != MsgCatchupStartResp {
				relResp()
				return CatchupStartRespMsg{}, fmt.Errorf("%w: unexpected catchup start response id %d", ErrInvalidMessage, rID)
			}
			roundResp, decErr := DecodeCatchupStartResp(rPayload)
			relResp()
			if decErr != nil {
				return CatchupStartRespMsg{}, decErr
			}
			if !roundResp.OK {
				return CatchupStartRespMsg{}, fmt.Errorf("%w: %s", ErrCatchupAborted, roundResp.ErrMsg)
			}
			if !acceptsEngineTag(roundResp.EngineTag) {
				abortRemoteSession(roundResp.SessionID)
				return CatchupStartRespMsg{}, fmt.Errorf("%w: primary sent %q, local store is %q", ErrSnapshotEngineMismatch, roundResp.EngineTag, tag)
			}
			return roundResp, nil
		}

		resetLiveReceiver := func() error {
			r.catchupRecvMu.Lock()
			if r.catchupRecv == recv {
				r.catchupRecv = nil
			}
			r.catchupRecvMu.Unlock()

			recv.mu.Lock()
			recv.closing = true
			recv.signalLocked()
			recv.mu.Unlock()

			if !walClosed {
				_ = catchupWAL.Close()
				walClosed = true
			}
			if err := wipeFileStore(catchupFS); err != nil {
				return fmt.Errorf("cluster: wipe catchup wal for retry round: %w", err)
			}
			nextWAL, err := wal.Open(catchupFS,
				wal.WithClock(r.cfg.Clock),
				wal.WithLogger(r.logger),
				wal.WithPerShardLSN(true),
				wal.WithDisableSync(true),
			)
			if err != nil {
				return fmt.Errorf("cluster: reopen catchup wal for retry round: %w", err)
			}
			nextSID := r.nextUniqueCatchupSessionID(r.nodeID)
			nextRecv := &followerCatchupReceiver{
				sessionID:  nextSID,
				shardID:    r.shardID,
				catchupWAL: nextWAL,
				notifyCh:   make(chan struct{}),
			}
			catchupWAL = nextWAL
			walClosed = false
			sessionID = nextSID
			recv = nextRecv
			r.catchupRecvMu.Lock()
			r.catchupRecv = nextRecv
			r.catchupRecvMu.Unlock()
			return nil
		}

		overflowRounds := 0
		var pendingOverflowErr error
		for {
			copyErr := pendingOverflowErr
			pendingOverflowErr = nil
			if copyErr == nil {
				copyErr = r.copySnapshotFiles(catchupCtx, primaryAddr, startResp, &transferredBytes, reuseCache)
			}
			if copyErr == nil {
				if reuseCache != nil && overflowRounds > 0 {
					// Prune any cached immutable files from earlier rounds that
					// were compacted away before the final snapshot manifest.
					finalKeep := make(map[string]struct{}, len(startResp.ColdBlocks)+len(startResp.AuxSegments))
					for _, b := range startResp.ColdBlocks {
						finalKeep[b.Filename] = struct{}{}
					}
					for _, seg := range startResp.AuxSegments {
						finalKeep[seg.Filename] = struct{}{}
					}
					if pruneErr := reuseCache.store.PruneSnapshotInstall(finalKeep); pruneErr != nil {
						failReason = catchupFailInstall
						return fmt.Errorf("cluster: prune snapshot install dir: %w", pruneErr)
					}
				}
				break
			}

			// When the live buffer overflows during a large cold copy (such as
			// a KV Pebble snapshot with 256 KiB-4 MiB values on a slow link),
			// avoid wiping downloaded SSTs and retrying from scratch forever:
			// run a copy-only prewarm pass without attaching a live buffer to
			// transfer immutable SSTs, then retry a live round reusing them so
			// only the small delta SSTs and metadata cross while Stream 0 runs.
			if !isCatchupLiveOverflowErr(copyErr) || reuseCache == nil || overflowRounds >= maxCatchupOverflowRounds || catchupCtx.Err() != nil {
				if isCatchupLiveOverflowErr(copyErr) {
					failReason = catchupFailTailOverflow
				} else {
					failReason = catchupFailChunkCopy
				}
				return copyErr
			}
			overflowRounds++
			r.log().Info("cluster: catchup live buffer overflowed during cold copy; prewarming immutable snapshot files",
				"shard_id", r.shardID,
				"shard_kind", shardKindNames[shardKindIndex(r.kind)],
				"node_id", r.nodeID,
				"round", overflowRounds,
				"cached_files", reuseCache.count(),
			)

			// Clean up the aborted live session and remove any partial or
			// non-immutable files from the staging directory before prewarming.
			if startedOnPrimary {
				abortRemoteSession(startResp.SessionID)
				startedOnPrimary = false
			}
			if pruneErr := reuseCache.store.PruneSnapshotInstall(reuseCache.keepSet()); pruneErr != nil {
				failReason = catchupFailInstall
				return fmt.Errorf("cluster: prune partial snapshot files before prewarm: %w", pruneErr)
			}

			// Prewarm pass (SkipLiveStream: true): transfer all remaining
			// immutable files without attaching a bounded live buffer. Round 1
			// prewarm stays unpaced to avoid throttling primary writes when the
			// follower link can outrun writes; later prewarm rounds request
			// pacing so even W >= B shrinks geometrically.
			prewarmSID := r.nextUniqueCatchupSessionID(r.nodeID)
			prewarmResp, prewarmStartErr := startRoundSession(prewarmSID, true, overflowRounds >= 2)
			if prewarmStartErr != nil {
				failReason = catchupFailStartRPC
				return prewarmStartErr
			}
			if prewarmResp.SnapshotInstanceID == 0 {
				abortRemoteSession(prewarmResp.SessionID)
				failReason = catchupFailTailOverflow
				return copyErr
			}
			if prewarmResp.SnapshotInstanceID != reuseCache.instanceID {
				if resetErr := reuseCache.resetForInstance(prewarmResp.SnapshotInstanceID); resetErr != nil {
					abortRemoteSession(prewarmResp.SessionID)
					failReason = catchupFailInstall
					return fmt.Errorf("cluster: reset snapshot reuse cache: %w", resetErr)
				}
			}
			prewarmOnlyResp := prewarmResp
			prewarmOnlyResp.ColdBlocks = nil
			prewarmOnlyResp.AuxSegments = nil
			for _, b := range prewarmResp.ColdBlocks {
				if reuseCache.store.IsImmutableSnapshotFile(SnapshotFamilyBlock, b.Filename) {
					prewarmOnlyResp.ColdBlocks = append(prewarmOnlyResp.ColdBlocks, b)
				}
			}
			prewarmCopyErr := r.copySnapshotFiles(catchupCtx, primaryAddr, prewarmOnlyResp, &transferredBytes, reuseCache)
			abortRemoteSession(prewarmResp.SessionID)
			if prewarmCopyErr != nil {
				failReason = catchupFailChunkCopy
				return prewarmCopyErr
			}
			if pruneErr := reuseCache.store.PruneSnapshotInstall(reuseCache.keepSet()); pruneErr != nil {
				failReason = catchupFailInstall
				return fmt.Errorf("cluster: prune snapshot files after prewarm: %w", pruneErr)
			}

			// Start the next live round with a fresh catchupWAL and session ID,
			// reusing all finalized immutable files from the prewarm pass.
			if err := resetLiveReceiver(); err != nil {
				failReason = catchupFailReplay
				return err
			}
			nextResp, nextStartErr := startRoundSession(sessionID, false, false)
			if nextStartErr != nil {
				if isCatchupLiveOverflowErr(nextStartErr) {
					pendingOverflowErr = nextStartErr
					continue
				}
				failReason = catchupFailStartRPC
				return nextStartErr
			}
			startedOnPrimary = true
			if nextResp.DeltaMode {
				failReason = catchupFailStartRejected
				return fmt.Errorf("%w: unexpected delta response on full catchup retry", ErrCatchupAborted)
			}
			if nextResp.SnapshotInstanceID != reuseCache.instanceID {
				if resetErr := reuseCache.resetForInstance(nextResp.SnapshotInstanceID); resetErr != nil {
					failReason = catchupFailInstall
					return fmt.Errorf("cluster: reset snapshot reuse cache: %w", resetErr)
				}
			}
			startResp = nextResp
		}

		if err := catchupCtx.Err(); err != nil {
			return err
		}
		if startResp.SnapLSN > 0 && startResp.PrefixHash == 0 {
			failReason = catchupFailInstall
			return fmt.Errorf("cluster: snapshot reset at lsn %d missing PrefixHash: %w",
				startResp.SnapLSN, wal.ErrPrefixHashMismatch)
		}
		resetErr := func() error {
			stopKeepalive := r.startCatchupInstallKeepalive(catchupCtx, primaryAddr, startResp.SessionID, startResp.SnapLSN)
			defer stopKeepalive()
			return r.snap.ResetFromSnapshot(startResp.Term, startResp.SnapLSN, startResp.PrefixHash)
		}()
		if resetErr != nil {
			failReason = catchupFailInstall
			return fmt.Errorf("cluster: reset from cold snapshot: %w", resetErr)
		}
		installDone = true
		r.setLocalDataWiped(false)
	} else {
		failReason = catchupFailInstall
		return ErrSnapshotUnsupported
	}

	if err := catchupCtx.Err(); err != nil {
		return err
	}

	sim.BuggifyYield("replica.catchup.before_replay_live")

	failReplay := func(err error) {
		failReason = catchupFailReplay
		if isDeltaFatalDivergenceErr(err) {
			r.follower.SetNeedsCatchup(true)
		}
	}
	appliedLSN := startResp.SnapLSN
	passTimeSlice := min(max(r.catchupRPCTimeout()/4, 50*time.Millisecond), time.Second)
	recheckWait := min(max(r.catchupRPCTimeout()/8, 10*time.Millisecond), 50*time.Millisecond)

	// keep the live stream open and replay catchupWAL in passes until the
	// primary measures a gap of at most CloseAt.  catchupCtx and the primary
	// stall watchdog end the loop, and the live stream never closes while the
	// primary reports a larger gap.  an inline delta with no live records skips
	// the gap check.  a streamed delta or full catchup asks the primary, so a
	// first live batch that is still in flight cannot close the stream early
	// and miss records that the tail dropped.
	firstPass := true
	for {
		if err := catchupCtx.Err(); err != nil {
			return err
		}
		recv.mu.Lock()
		recvErr := recv.err
		initialized := recv.initialized
		recv.mu.Unlock()
		if recvErr != nil {
			failReason = catchupFailLiveStream
			return fmt.Errorf("cluster: catchup live stream failed: %w", recvErr)
		}
		if firstPass && startResp.DeltaMode && !startResp.DeltaStream && !initialized {
			break
		}
		firstPass = false

		canClose, err := r.sendCatchupGapCheck(catchupCtx, primaryAddr, startResp.SessionID, appliedLSN)
		if err != nil {
			if isCatchupLiveOverflowErr(err) {
				failReason = catchupFailTailOverflow
			} else {
				failReason = catchupFailReplay
			}
			return fmt.Errorf("cluster: catchup live replay progress check: %w", err)
		}
		if canClose {
			break
		}

		// the gap is above CloseAt.  read catchupWAL again, and wait for live
		// records that are still in flight.  a close now misses records that
		// the tail dropped.
		recv.mu.Lock()
		recvErr = recv.err
		initialized = recv.initialized
		targetLSN := recv.lastLSN
		leaderCommittedLSN := max(startResp.SnapLSN, recv.leaderCommittedLSN)
		notifyCh := recv.notifyCh
		recv.mu.Unlock()
		if recvErr != nil {
			failReason = catchupFailLiveStream
			return fmt.Errorf("cluster: catchup live stream failed: %w", recvErr)
		}
		if !initialized || targetLSN <= appliedLSN {
			timerCh := make(chan struct{})
			timer := r.cfg.Clock.AfterFunc(recheckWait, func() { close(timerCh) })
			select {
			case <-notifyCh:
				timer.Stop()
			case <-timerCh:
			case <-catchupCtx.Done():
				timer.Stop()
				return catchupCtx.Err()
			}
			continue
		}

		if err := catchupWAL.Flush(); err != nil {
			failReason = catchupFailReplay
			return fmt.Errorf("cluster: flush catchup wal: %w", err)
		}
		passStartMono := r.cfg.Clock.MonoNow()
		batcher := newCatchupReplayBatcher(r, catchupCtx, leaderCommittedLSN, replayKeepalive)
		err = catchupWAL.ReplayShardRange(r.shardID, appliedLSN+1, targetLSN, func(rec wal.Record) error {
			if batcher.lastLSN > appliedLSN && r.cfg.Clock.MonoNow()-passStartMono >= passTimeSlice {
				return errCatchupPassSliceDone
			}
			return batcher.Add(rec)
		})
		if err != nil && !errors.Is(err, errCatchupPassSliceDone) {
			failReplay(err)
			return fmt.Errorf("cluster: replay catchup wal: %w", err)
		}
		if err := batcher.Flush(); err != nil {
			failReplay(err)
			return fmt.Errorf("cluster: apply catchup wal batch: %w", err)
		}
		if batcher.lastLSN > appliedLSN {
			appliedLSN = batcher.lastLSN
		}
	}

	// Close Stream 0 now that catchupWAL is converged near the live
	// tip, flush any last records, and replay only the tiny remaining suffix.
	recv.mu.Lock()
	recv.closing = true
	recvErr := recv.err
	initialized := recv.initialized
	finalLastLSN := recv.lastLSN
	leaderCommittedLSN := max(startResp.SnapLSN, recv.leaderCommittedLSN)
	recv.mu.Unlock()
	if recvErr != nil {
		failReason = catchupFailLiveStream
		return fmt.Errorf("cluster: catchup live stream failed: %w", recvErr)
	}

	if err := catchupWAL.Flush(); err != nil {
		failReason = catchupFailReplay
		return fmt.Errorf("cluster: flush catchup wal: %w", err)
	}

	if initialized && finalLastLSN > appliedLSN {
		batcher := newCatchupReplayBatcher(r, catchupCtx, leaderCommittedLSN, replayKeepalive)
		err := catchupWAL.ReplayShard(r.shardID, appliedLSN+1, func(rec wal.Record) error {
			return batcher.Add(rec)
		})
		if err != nil {
			failReplay(err)
			return fmt.Errorf("cluster: replay catchup wal: %w", err)
		}
		if err := batcher.Flush(); err != nil {
			failReplay(err)
			return fmt.Errorf("cluster: apply catchup wal batch: %w", err)
		}
		if batcher.lastLSN > appliedLSN {
			appliedLSN = batcher.lastLSN
		}
	} else if initialized && leaderCommittedLSN > r.store.CommittedLSN() {
		if commitTo := min(leaderCommittedLSN, appliedLSN); commitTo > r.store.CommittedLSN() {
			if err := r.store.ApplyReplicatedWithCommit(nil, commitTo); err != nil {
				failReplay(err)
				return fmt.Errorf("cluster: apply catchup commit watermark: %w", err)
			}
		}
	}

	if err := catchupWAL.Close(); err != nil {
		failReason = catchupFailReplay
		return fmt.Errorf("cluster: close catchup wal: %w", err)
	}
	walClosed = true
	if err := wipeFileStore(catchupFS); err != nil {
		failReason = catchupFailReplay
		return fmt.Errorf("cluster: wipe catchup wal: %w", err)
	}

	sim.BuggifyYield("replica.catchup.before_done_rpc")
	doneWaitCh = make(chan struct{})
	waitReplyCh := make(chan error, 1)
	if !r.sendEvent(catchupCtx, evCatchupSetDoneWait{doneCh: catchupDone, waitCh: doneWaitCh, replyCh: waitReplyCh}) {
		if catchupCtx.Err() != nil {
			return catchupCtx.Err()
		}
		return ErrCatchupAborted
	}
	select {
	case waitErr := <-waitReplyCh:
		if waitErr != nil {
			return waitErr
		}
	case <-r.evStopCh:
		return ErrReplicaClosed
	case <-catchupCtx.Done():
		return catchupCtx.Err()
	}

	if r.storeNeedsCatchup() {
		failReason = catchupFailAborted
		return ErrCatchupAborted
	}

	// a lost reply leaves the verified delta on disk.  the next
	// attempt can use it if the store still has a valid fence.
	fenceAfterDoneFailure := func() {
		_, _, _, err := r.store.Fence()
		if !startResp.DeltaStream || err != nil || r.storeNeedsCatchup() {
			r.follower.SetNeedsCatchup(true)
		}
	}
	donePayload := EncodeCatchupDoneReq(CatchupDoneReqMsg{
		ShardID:        r.shardID,
		SessionID:      startResp.SessionID,
		FollowerID:     r.nodeID,
		FollowerBootID: r.cfg.BootID,
		AppliedLSN:     appliedLSN,
		Abort:          false,
	})
	doneCtx, cancelDone := withClockTimeout(catchupCtx, r.cfg.Clock, r.catchupRPCTimeout())
	doneRespID, doneRespPayload, err := r.cfg.Transport.Call(doneCtx, primaryAddr, MsgCatchupDoneReq, donePayload)
	err = clockTimeoutErr(doneCtx, catchupCtx, err)
	cancelDone()
	if err != nil {
		fenceAfterDoneFailure()
		failReason = catchupFailDoneRPC
		return fmt.Errorf("cluster: catchup done rpc: %w", err)
	}
	startedOnPrimary = false
	if doneRespID != MsgCatchupDoneResp {
		fenceAfterDoneFailure()
		failReason = catchupFailDoneRPC
		return fmt.Errorf("%w: unexpected catchup done response id %d", ErrInvalidMessage, doneRespID)
	}
	doneResp, err := DecodeCatchupDoneResp(doneRespPayload)
	if err != nil {
		fenceAfterDoneFailure()
		failReason = catchupFailDoneRPC
		return err
	}
	if !doneResp.OK || (startResp.DeltaStream && (doneResp.SessionID != sessionID || doneResp.ShardID != r.shardID)) {
		fenceAfterDoneFailure()
		if strings.Contains(doneResp.ErrMsg, errCatchupLiveOverflow.Error()) {
			failReason = catchupFailTailOverflow
		} else if strings.Contains(doneResp.ErrMsg, ErrCatchupStalled.Error()) {
			failReason = catchupFailStallTimeout
		} else {
			failReason = catchupFailAborted
		}
		return fmt.Errorf("%w: %s", ErrCatchupAborted, doneResp.ErrMsg)
	}

	finCh := make(chan error, 1)
	if !r.sendEvent(catchupCtx, evCatchupFinish{
		doneCh:  catchupDone,
		waitCh:  doneWaitCh,
		success: true,
		epoch:   epoch,
		term:    startResp.Term,
		replyCh: finCh,
	}) {
		r.follower.SetNeedsCatchup(true)
		if catchupCtx.Err() != nil {
			return catchupCtx.Err()
		}
		return ErrCatchupAborted
	}
	select {
	case finErr := <-finCh:
		if finErr != nil {
			r.follower.SetNeedsCatchup(true)
			return finErr
		}
	case <-r.evStopCh:
		return ErrReplicaClosed
	case <-catchupCtx.Done():
		r.follower.SetNeedsCatchup(true)
		return catchupCtx.Err()
	}

	completed = true
	return nil
}

type catchupFileTask struct {
	filename string
	size     int64
	checksum uint32
	family   SnapshotFileFamily
}

type catchupReuseKey struct {
	family SnapshotFileFamily
	name   string
}

type catchupReuseEntry struct {
	size     int64
	checksum uint32
}

type catchupReuseCache struct {
	store      ReusableSnapshotStore
	instanceID uint64
	mu         sync.Mutex
	finalized  map[catchupReuseKey]catchupReuseEntry
}

func (c *catchupReuseCache) canSkip(task catchupFileTask) bool {
	if c == nil || c.instanceID == 0 || task.size <= 0 {
		return false
	}
	if !c.store.IsImmutableSnapshotFile(task.family, task.filename) {
		return false
	}
	c.mu.Lock()
	entry, ok := c.finalized[catchupReuseKey{family: task.family, name: task.filename}]
	c.mu.Unlock()
	return ok && entry.size == task.size && entry.checksum == task.checksum
}

func (c *catchupReuseCache) recordFinalized(task catchupFileTask) {
	if c == nil || c.instanceID == 0 || task.size <= 0 {
		return
	}
	if !c.store.IsImmutableSnapshotFile(task.family, task.filename) {
		return
	}
	c.mu.Lock()
	c.finalized[catchupReuseKey{family: task.family, name: task.filename}] = catchupReuseEntry{
		size:     task.size,
		checksum: task.checksum,
	}
	c.mu.Unlock()
}

func (c *catchupReuseCache) count() int {
	if c == nil {
		return 0
	}
	c.mu.Lock()
	n := len(c.finalized)
	c.mu.Unlock()
	return n
}

func (c *catchupReuseCache) keepSet() map[string]struct{} {
	if c == nil {
		return nil
	}
	c.mu.Lock()
	keep := make(map[string]struct{}, len(c.finalized))
	for k := range c.finalized {
		keep[k.name] = struct{}{}
	}
	c.mu.Unlock()
	return keep
}

func (c *catchupReuseCache) resetForInstance(newInstanceID uint64) error {
	if c == nil {
		return nil
	}
	c.mu.Lock()
	clear(c.finalized)
	c.instanceID = newInstanceID
	c.mu.Unlock()
	return c.store.PruneSnapshotInstall(nil)
}

func (r *Replica) copySnapshotFiles(ctx context.Context, primaryAddr string, resp CatchupStartRespMsg, transferredBytes *atomic.Int64, reuseCache *catchupReuseCache) error {
	tasks := make([]catchupFileTask, 0, len(resp.ColdBlocks)+len(resp.AuxSegments))
	for _, b := range resp.ColdBlocks {
		task := catchupFileTask{
			filename: b.Filename,
			size:     b.Size,
			checksum: b.Checksum,
			family:   SnapshotFamilyBlock,
		}
		if reuseCache.canSkip(task) {
			continue
		}
		tasks = append(tasks, task)
	}
	for _, seg := range resp.AuxSegments {
		task := catchupFileTask{
			filename: seg.Filename,
			size:     seg.Size,
			checksum: seg.Checksum,
			family:   SnapshotFamilyAux,
		}
		if reuseCache.canSkip(task) {
			continue
		}
		tasks = append(tasks, task)
	}
	if len(tasks) == 0 {
		return nil
	}

	workers := r.cfg.CatchupConcurrency
	if workers <= 0 {
		workers = defaultCatchupConcurrency
	}
	if workers > len(tasks) {
		workers = len(tasks)
	}
	chunkSize := r.cfg.CatchupChunkBytes
	if chunkSize <= 0 {
		chunkSize = DefaultCatchupChunkBytes
	}

	workCtx, cancel := context.WithCancel(ctx)
	defer cancel()

	taskCh := make(chan catchupFileTask, len(tasks))
	for _, t := range tasks {
		taskCh <- t
	}
	close(taskCh)

	var (
		wg       sync.WaitGroup
		errMu    sync.Mutex
		firstErr error
	)
	setErr := func(err error) {
		errMu.Lock()
		if firstErr == nil {
			firstErr = err
			cancel()
		}
		errMu.Unlock()
	}

	for range workers {
		wg.Add(1)
		go func() {
			defer wg.Done()
			for task := range taskCh {
				if workCtx.Err() != nil {
					return
				}
				if err := r.copyOneSnapshotFile(workCtx, primaryAddr, resp.SessionID, task, chunkSize, transferredBytes); err != nil {
					setErr(err)
					return
				}
				reuseCache.recordFinalized(task)
			}
		}()
	}
	wg.Wait()
	return firstErr
}

func (r *Replica) copyOneSnapshotFile(
	ctx context.Context,
	primaryAddr string,
	sessionID uint64,
	task catchupFileTask,
	chunkSize int,
	transferredBytes *atomic.Int64,
) error {
	if task.size == 0 {
		if err := ctx.Err(); err != nil {
			return err
		}
		if err := r.snap.WriteSnapshotChunk(task.family, task.filename, 0, nil); err != nil {
			return err
		}
		return r.snap.FinalizeSnapshotFile(task.family, task.filename, task.checksum)
	}

	var offset int64
	reqMsgID := MsgCatchupBlockChunkReq
	wantRespID := MsgCatchupBlockChunkResp
	if task.family == SnapshotFamilyAux {
		reqMsgID = MsgCatchupAuxChunkReq
		wantRespID = MsgCatchupAuxChunkResp
	}

	for offset < task.size {
		if err := ctx.Err(); err != nil {
			return err
		}
		reqLen := int64(chunkSize)
		if task.size-offset < reqLen {
			reqLen = task.size - offset
		}
		payload := EncodeCatchupChunkReq(CatchupChunkReqMsg{
			ShardID:   r.shardID,
			SessionID: sessionID,
			Filename:  task.filename,
			Offset:    offset,
			Length:    int32(reqLen),
		})
		chunkCtx, cancelChunk := withClockTimeout(ctx, r.cfg.Clock, r.catchupRPCTimeout())
		respID, respPayload, releaseResp, err := callBulkPooled(chunkCtx, r.cfg.Transport, primaryAddr, reqMsgID, payload)
		err = clockTimeoutErr(chunkCtx, ctx, err)
		cancelChunk()
		if err != nil {
			return fmt.Errorf("cluster: catchup chunk %s@%d: %w", task.filename, offset, err)
		}
		if respID != wantRespID {
			releaseResp()
			return fmt.Errorf("%w: unexpected chunk response id %d", ErrInvalidMessage, respID)
		}
		chunkResp, err := DecodeCatchupChunkResp(respPayload)
		releaseResp()
		if err != nil {
			return err
		}
		if !chunkResp.OK {
			return fmt.Errorf("%w: %s", ErrCatchupAborted, chunkResp.ErrMsg)
		}
		if len(chunkResp.Data) > 0 {
			if r.cfg.CatchupLimiter != nil {
				if err := r.cfg.CatchupLimiter.Wait(ctx, int64(len(chunkResp.Data))); err != nil {
					return err
				}
			}
			if err := r.snap.WriteSnapshotChunk(task.family, task.filename, offset, chunkResp.Data); err != nil {
				return err
			}
			if transferredBytes != nil {
				transferredBytes.Add(int64(len(chunkResp.Data)))
			}
			r.cfg.metrics.recordCatchupStreamRX(uint64(len(chunkResp.Data)))
			offset += int64(len(chunkResp.Data))
		}
		if chunkResp.EOF {
			break
		}
		if len(chunkResp.Data) == 0 {
			return fmt.Errorf("%w: zero-byte non-EOF chunk for %s", ErrCatchupAborted, task.filename)
		}
	}

	if offset != task.size {
		return fmt.Errorf("%w: truncated snapshot file %s (%d != %d)", ErrCatchupAborted, task.filename, offset, task.size)
	}
	return r.snap.FinalizeSnapshotFile(task.family, task.filename, task.checksum)
}

type catchupReplayBatcher struct {
	replica            *Replica
	ctx                context.Context
	leaderCommittedLSN uint64
	maxBatchBytes      int
	batch              []wal.Record
	batchBytes         int
	lastLSN            uint64
	onProgress         func(appliedLSN uint64) error
	lastKeepaliveMono  time.Duration
	keepaliveInterval  time.Duration
}

func newCatchupReplayBatcher(
	r *Replica,
	ctx context.Context,
	leaderCommittedLSN uint64,
	onProgress func(appliedLSN uint64) error,
) *catchupReplayBatcher {
	timeout := r.cfg.CatchupStallTimeout
	if timeout <= 0 {
		timeout = defaultCatchupStallTimeout
	}
	keepaliveInterval := max(timeout/2, 10*time.Millisecond)
	return &catchupReplayBatcher{
		replica:            r,
		ctx:                ctx,
		leaderCommittedLSN: leaderCommittedLSN,
		maxBatchBytes:      r.catchupReplayMaxBatchBytes(),
		batch:              make([]wal.Record, 0, catchupReplayMaxBatchRecords),
		onProgress:         onProgress,
		lastKeepaliveMono:  r.cfg.Clock.MonoNow(),
		keepaliveInterval:  keepaliveInterval,
	}
}

func (b *catchupReplayBatcher) maybeReportProgress(lsn uint64) error {
	if b.onProgress == nil || lsn == 0 {
		return nil
	}
	nowMono := b.replica.cfg.Clock.MonoNow()
	if nowMono-b.lastKeepaliveMono < b.keepaliveInterval {
		return nil
	}
	if err := b.onProgress(lsn); err != nil {
		return err
	}
	b.lastKeepaliveMono = b.replica.cfg.Clock.MonoNow()
	return nil
}

func (b *catchupReplayBatcher) Add(rec wal.Record) error {
	if rec.LSN > 0 && rec.PrefixHash == 0 {
		return fmt.Errorf("replicated record at lsn %d missing prefix hash", rec.LSN)
	}
	recBytes := catchupReplayRecordBytes(rec)
	if len(b.batch) > 0 && (len(b.batch) >= catchupReplayMaxBatchRecords || b.batchBytes+recBytes > b.maxBatchBytes) {
		if err := b.Flush(); err != nil {
			return err
		}
	}
	b.batch = append(b.batch, rec)
	b.batchBytes += recBytes
	if len(b.batch) >= catchupReplayMaxBatchRecords || b.batchBytes >= b.maxBatchBytes {
		return b.Flush()
	}
	return nil
}

func (b *catchupReplayBatcher) Flush() error {
	if len(b.batch) == 0 {
		return nil
	}
	if err := b.replica.applyCatchupBatchWithDrain(b.ctx, b.batch, b.leaderCommittedLSN, b.maybeReportProgress); err != nil {
		return err
	}
	b.lastLSN = b.batch[len(b.batch)-1].LSN
	clear(b.batch)
	b.batch = b.batch[:0]
	b.batchBytes = 0
	return b.maybeReportProgress(b.lastLSN)
}

func (r *Replica) catchupInstallKeepaliveInterval() time.Duration {
	timeout := r.cfg.CatchupStallTimeout
	if timeout <= 0 {
		timeout = defaultCatchupStallTimeout
	}
	interval := min(timeout/3, 2*time.Second)
	if interval < 10*time.Millisecond {
		interval = 10 * time.Millisecond
	}
	return interval
}

// startCatchupInstallKeepalive spawns a lightweight background heartbeat while
// ResetFromSnapshot or idem.Restore is rebuilding local state from the copied
// snapshot. The returned stop function cancels and joins the goroutine and
// must be called before replay or returning from runCatchup.
func (r *Replica) startCatchupInstallKeepalive(
	parentCtx context.Context,
	primaryAddr string,
	sessionID uint64,
	snapLSN uint64,
) (stop func()) {
	if r.cfg.Transport == nil || primaryAddr == "" {
		return func() {}
	}
	interval := r.catchupInstallKeepaliveInterval()
	kaCtx, kaCancel := context.WithCancel(parentCtx)
	done := make(chan struct{})
	go func() {
		defer close(done)
		for {
			if err := sleepClock(kaCtx, r.cfg.Clock, interval); err != nil {
				return
			}
			if err := r.sendCatchupReplayKeepalive(kaCtx, primaryAddr, sessionID, snapLSN); err != nil {
				if kaCtx.Err() != nil || errors.Is(err, ErrCatchupAborted) {
					return
				}
			}
		}
	}()
	return func() {
		kaCancel()
		<-done
	}
}

func (r *Replica) sendCatchupGapCheck(ctx context.Context, primaryAddr string, sessionID, appliedLSN uint64) (bool, error) {
	if r.cfg.Transport == nil || primaryAddr == "" {
		return true, nil
	}
	timeout := r.cfg.CatchupStallTimeout
	if timeout <= 0 {
		timeout = defaultCatchupStallTimeout
	}
	callCtx, cancel := withClockTimeout(ctx, r.cfg.Clock, timeout)
	defer cancel()
	payload := EncodeCatchupChunkReq(CatchupChunkReqMsg{
		ShardID:   r.shardID,
		SessionID: sessionID,
		Offset:    int64(appliedLSN),
		Length:    catchupGapCheckLen,
	})
	respID, respPayload, err := r.cfg.Transport.Call(callCtx, primaryAddr, MsgCatchupBlockChunkReq, payload)
	err = clockTimeoutErr(callCtx, ctx, err)
	if err != nil {
		return false, err
	}
	if respID != MsgCatchupBlockChunkResp {
		return false, fmt.Errorf("%w: unexpected catchup live replay check response id %d", ErrInvalidMessage, respID)
	}
	resp, err := DecodeCatchupChunkResp(respPayload)
	if err != nil {
		return false, err
	}
	if !resp.OK {
		return false, fmt.Errorf("%w: %s", ErrCatchupAborted, resp.ErrMsg)
	}
	return resp.EOF, nil
}

func (r *Replica) sendCatchupReplayKeepalive(ctx context.Context, primaryAddr string, sessionID, appliedLSN uint64) error {
	if r.cfg.Transport == nil || primaryAddr == "" {
		return nil
	}
	timeout := r.cfg.CatchupStallTimeout
	if timeout <= 0 {
		timeout = defaultCatchupStallTimeout
	}
	callCtx, cancel := withClockTimeout(ctx, r.cfg.Clock, timeout)
	defer cancel()
	payload := EncodeCatchupChunkReq(CatchupChunkReqMsg{
		ShardID:   r.shardID,
		SessionID: sessionID,
		Offset:    int64(appliedLSN),
		Length:    0,
	})
	respID, respPayload, err := r.cfg.Transport.Call(callCtx, primaryAddr, MsgCatchupBlockChunkReq, payload)
	if err != nil {
		return err
	}
	if respID != MsgCatchupBlockChunkResp {
		return fmt.Errorf("%w: unexpected catchup keepalive response id %d", ErrInvalidMessage, respID)
	}
	resp, err := DecodeCatchupChunkResp(respPayload)
	if err != nil {
		return err
	}
	if !resp.OK {
		return fmt.Errorf("%w: %s", ErrCatchupAborted, resp.ErrMsg)
	}
	return nil
}

func validateReplicatedRecordHashes(records []wal.Record) error {
	for i := range records {
		if records[i].LSN > 0 && records[i].PrefixHash == 0 {
			return fmt.Errorf("replicated record at lsn %d missing prefix hash", records[i].LSN)
		}
	}
	return nil
}

func (r *Replica) catchupReplayMaxBatchBytes() int {
	var budget int64
	if ob, ok := r.store.(interface{ OverlayBudget() int64 }); ok {
		budget = ob.OverlayBudget()
	} else if kv, ok := r.store.(*KVShard); ok {
		if tbl := kv.Table(); tbl != nil {
			budget = tbl.OverlayBudget()
		}
	}
	if budget > 0 {
		half := budget / 2
		if half < 1 {
			half = 1
		}
		if half > catchupReplayMaxBytesCap {
			return catchupReplayMaxBytesCap
		}
		return int(half)
	}
	return catchupReplayDefaultMaxBytes
}

func catchupReplayRecordBytes(rec wal.Record) int {
	return catchupReplayRecordOverhead + len(rec.Payload)
}

func (r *Replica) drainCatchupOverlay(ctx context.Context, leaderCommittedLSN uint64) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	// the overlay rejected the batch.  only records already in the
	// durable WAL can commit before the next append.
	_, durable, _, _ := r.store.WALState()
	if commitTo := min(leaderCommittedLSN, durable); commitTo > r.store.CommittedLSN() {
		if err := r.store.ApplyReplicatedWithCommit(nil, commitTo); err != nil {
			return err
		}
	}
	if cf, ok := r.store.(contextFlushPendingStore); ok {
		return cf.FlushPendingReplicatedContext(ctx)
	}
	if err := ctx.Err(); err != nil {
		return err
	}
	return r.store.FlushPendingReplicated()
}

func (r *Replica) applyCatchupBatchWithDrain(
	ctx context.Context,
	batch []wal.Record,
	leaderCommittedLSN uint64,
	onProgress func(uint64) error,
) error {
	if len(batch) == 0 {
		return nil
	}
	if err := validateReplicatedRecordHashes(batch); err != nil {
		return err
	}
	if err := ctx.Err(); err != nil {
		return err
	}
	floorBPS := r.cfg.SlowFollowerFloorBytesPerSec
	if floorBPS == 0 {
		floorBPS = DefaultSlowFollowerFloorBytesPerSec
	}
	applyAndRecord := func(recs []wal.Record) error {
		startMono := r.cfg.Clock.MonoNow()
		// a chunk can require several WAL appends.  a failed retry must
		// leave the commit at or below the last successful append.
		commitTo := min(leaderCommittedLSN, recs[len(recs)-1].LSN)
		err := r.store.ApplyReplicatedWithCommit(recs, commitTo)
		if err == nil && r.follower != nil {
			endMono := r.cfg.Clock.MonoNow()
			rawUS := uint64(max(endMono-startMono, 0) / time.Microsecond)
			var batchBytes uint64
			for i := range recs {
				batchBytes += uint64(replRecordHeaderBytes + len(recs[i].Payload))
			}
			var sizeAllowanceUS uint64
			if floorBPS > 0 && batchBytes > 0 {
				sizeAllowanceUS = batchBytes * 1_000_000 / floorBPS
			}
			effectiveUS := rawUS
			if sizeAllowanceUS < effectiveUS {
				effectiveUS -= sizeAllowanceUS
			} else {
				effectiveUS = 0
			}
			r.follower.RecordApplyLatency(endMono, effectiveUS)
		}
		return err
	}
	err := applyAndRecord(batch)
	if err == nil {
		return nil
	}
	if _, isOverload := asOverloadError(err); !isOverload {
		return err
	}
	if drainErr := r.drainCatchupOverlay(ctx, leaderCommittedLSN); drainErr != nil {
		return drainErr
	}
	err = applyAndRecord(batch)
	if err == nil {
		return nil
	}
	if _, isOverload := asOverloadError(err); !isOverload || len(batch) == 1 {
		return err
	}
	// The batch itself exceeds available overlay headroom (for example when
	// the store uses a small overlay budget or the batch straddles
	// leaderCommittedLSN). Apply one record at a time, draining committed
	// records whenever the overlay fills.
	for i := range batch {
		if err := ctx.Err(); err != nil {
			return err
		}
		single := batch[i : i+1]
		if err := applyAndRecord(single); err != nil {
			if _, isOverload := asOverloadError(err); !isOverload {
				return err
			}
			if drainErr := r.drainCatchupOverlay(ctx, leaderCommittedLSN); drainErr != nil {
				return drainErr
			}
			if err := applyAndRecord(single); err != nil {
				return err
			}
		}
		if onProgress != nil {
			if err := onProgress(single[0].LSN); err != nil {
				return err
			}
		}
	}
	return nil
}

// isDeltaFatalDivergenceErr reports whether err means that WAL records alone
// cannot repair this follower, for example because the WAL does not contain the
// imported data of a moved partition.  each new delta stops at the same record,
// so only a snapshot lets the follower rejoin.  a timeout or a full disk must
// not match, because the snapshot copies all data again.
func isDeltaFatalDivergenceErr(err error) bool {
	return errors.Is(err, ErrNeedCatchup) ||
		errors.Is(err, engine.ErrNeedCatchup) ||
		errors.Is(err, shard.ErrNeedsCatchup) ||
		errors.Is(err, stqueue.ErrNeedCatchup) ||
		errors.Is(err, coldlog.ErrNeedsCatchup) ||
		errors.Is(err, partition.ErrNonContiguousSeq) ||
		errors.Is(err, wal.ErrPrefixHashMismatch)
}

func wipeFileStore(fs sys.FileStore) error {
	names, err := fs.List()
	if err != nil {
		return err
	}
	for _, name := range names {
		if err := fs.Remove(name); err != nil {
			return err
		}
	}
	return fs.SyncDir()
}
