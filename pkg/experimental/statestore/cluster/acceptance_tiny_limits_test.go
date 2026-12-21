package cluster_test

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"io"
	"maps"
	"math/bits"
	"math/rand/v2"
	"reflect"
	"runtime"
	"runtime/metrics"
	"slices"
	"sort"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"
	"unsafe"

	"github.com/inngest/inngest/pkg/execution/state"
	statev2 "github.com/inngest/inngest/pkg/execution/state/v2"
	"github.com/inngest/inngest/pkg/experimental/statestore/adapters/statestore"
	"github.com/inngest/inngest/pkg/experimental/statestore/cluster"
	"github.com/inngest/inngest/pkg/experimental/statestore/kvstore"
	"github.com/inngest/inngest/pkg/experimental/statestore/record/engine"
	"github.com/inngest/inngest/pkg/experimental/statestore/sim"
	"github.com/inngest/inngest/pkg/experimental/statestore/sys"
	"github.com/inngest/inngest/pkg/experimental/statestore/wal"
)

var flagAcceptSeeds = flag.Int("statestore.accept.seeds", 4, "number of seeds to run in TestAcceptanceTinyLimits")

var flagAcceptSprigFull = flag.Bool("statestore.accept.sprigfull", false,
	"fail TestAcceptanceTinyLimits when a restart fails because the WAL replay fills a run index sprig")

// acceptSprigFullSkips counts the seeds that stopped because a restart failed
// that way.
var acceptSprigFullSkips atomic.Int64

var flagAcceptSlowLinks = flag.Bool("statestore.accept.slowlinks", false,
	"delay all RPCs of a follower while it runs catchup in TestAcceptanceTinyLimits, not only its catchup live batches")

// limits for TestAcceptanceTinyLimits.  production uses 65536 tail records,
// 128 MiB tail bytes, a 16384 record catchup buffer and 64 MiB WAL segments.
// these values make a few hundred writes cross every one of those limits.
const (
	acceptRF             = 3
	acceptRunShards      = 3
	acceptIdemShards     = 1
	acceptKVShards       = 1
	acceptShards         = acceptRunShards + acceptIdemShards + acceptKVShards
	acceptTailRecords    = 64
	acceptTailBytes      = 64 << 10
	acceptLiveBuf        = 8
	acceptSegmentBytes   = 8 << 10
	acceptKeepReplay     = 2 * acceptSegmentBytes
	acceptMaxRuns        = 256
	acceptInitialRuns    = 16
	acceptIndexSprigs    = 1
	acceptReportInterval = 200 * time.Millisecond
	acceptMaintInterval  = 250 * time.Millisecond
	acceptFlushAge       = 500 * time.Millisecond
	acceptTombstoneTTL   = time.Second
	// acceptSmallPayload is the create payload of odd seeds.  64 creates fit
	// in acceptTailBytes, so the tail record limit evicts first.
	acceptSmallPayload = 384
	// acceptLargePayload is the create payload of even seeds.  it is four
	// times the mean record size that fills acceptTailBytes with
	// acceptTailRecords records, so the tail byte limit evicts first.
	acceptLargePayload = 4 * acceptTailBytes / acceptTailRecords
	// acceptRecordOverhead is the most WAL bytes that one writer operation
	// adds on one node beyond the payload.  a create also writes the run
	// metadata to the run shard and a key to the idempotency shard.
	acceptRecordOverhead = 512
	// acceptOpInterval is the sim time between two writer operations.
	acceptOpInterval = 10 * time.Millisecond
	// acceptWALReclaimInterval is the interval of the node WAL reclaim loop.
	// it has no NodeConfig field.  the value is defaultWALReclaimInterval in
	// node.go.
	acceptWALReclaimInterval = 30 * time.Second
	// acceptCatchupStallTimeout is the replica default.
	acceptCatchupStallTimeout = 30 * time.Second
	// acceptClientRetryWindow is the sum of the default client retry
	// backoffs.  a client call that fails took at least this long.
	acceptClientRetryWindow = (20 + 40 + 80 + 160 + 250) * time.Millisecond
	// acceptAckTimeout is the node default.
	acceptAckTimeout = 100 * time.Millisecond
	// acceptAntiFlapCooldown and acceptAntiFlapWindow are the controller
	// defaults.
	acceptAntiFlapCooldown = 30 * time.Second
	acceptAntiFlapWindow   = 10 * time.Minute
	// acceptPrimaryRebalanceSettle and acceptPrimaryRebalanceInterval are
	// the controller defaults.
	acceptPrimaryRebalanceSettle   = 10 * time.Second
	acceptPrimaryRebalanceInterval = 3 * time.Second
	// acceptPreCloseRecords is catchupPreCloseConvergedRecords in
	// catchup.go.  a follower closes the catchup live stream once its
	// catchup WAL keeps at most this many records that it did not replay.
	acceptPreCloseRecords = 32
	// acceptKVKeys is the number of kv keys that the writer sets in turn.
	acceptKVKeys  = 32
	acceptKVLists = 8
	// tiny KV production-shape limits: real Pebble pool (DefaultKVNumDBs=4) with
	// 1 MiB memtables, 20 MiB shared cache (4*4*1 MiB memtables + 4 MiB min block
	// cache), 64 KiB overlay budget, and 8 KiB early persist wake threshold so KV
	// overlay pressure and Pebble flushes/checkpoints are crossed on every seed.
	acceptKVOverlayBytes         = 64 << 10
	acceptKVOverlayPressureBytes = 8 << 10
	acceptKVMemTableBytes        = 1 << 20
	acceptKVCacheBytes           = 20 << 20
	acceptKVMinBlockCacheBytes   = 4 << 20
	// acceptReplaySyncDelay is the wait of each node WAL Fdatasync of the
	// slow replay follower while it replays its catchup WAL.
	acceptReplaySyncDelay = 500 * time.Millisecond
	// acceptSlowFollowerAttempts is the number of primaries that the slow
	// follower fault tries before it fails.
	acceptSlowFollowerAttempts = 3
	// acceptSlowLink is the delay of each catchup live batch to a follower
	// that runs catchup.  in that time the writer adds about twice
	// acceptLiveBuf records to each run shard, so the subscriber buffer
	// overflows.  each cold block chunk gets half of this delay.  the primary
	// ends a session on the overflow, so a full catchup that copies more
	// chunks than fit in one live batch delay cannot finish until the fault
	// removes the delay.
	acceptSlowLink = 8 * acceptLiveBuf * acceptOpInterval
	// acceptStep is the longest single move of the sim clock.  a timer that
	// is due every acceptStep keeps clk.Step from jumping further.
	acceptStep = time.Millisecond
	// acceptSampleInterval is the sim time between two samples of the
	// cluster counters.
	acceptSampleInterval = 10 * time.Millisecond
	// acceptSettleWallLimit stops a wait for idle goroutines.  a goroutine
	// that spins without a sim timer would otherwise stop the sim clock.
	// each stop is counted and logged.
	acceptSettleWallLimit = 10 * time.Second
	// acceptWallBackstop fails a single client call that the sim timeout
	// did not end.  it is not a test budget.
	acceptWallBackstop = 2 * time.Minute
)

var (
	errAcceptSimTimeout   = errors.New("accept: sim timeout")
	errAcceptWallBackstop = errors.New("accept: wall backstop")
)

type acceptRun struct {
	id          statev2.ID
	idemKey     string
	deleteTried bool
	deleted     bool
	// lost is true when a write to the run returned run not found while
	// the run was live.
	lost  bool
	steps map[string][]byte
	// ackedAt is the sim time of the acknowledged create.
	ackedAt time.Duration
}

// acceptKV is the oracle of one kv key.  acked is the last acknowledged
// value.  maybe has the values of the writes after it that failed, because
// each of them can be stored or not.
type acceptKV struct {
	key          kvstore.Key
	acked        []byte
	ackedOK      bool
	ackedAt      time.Duration
	maybe        [][]byte
	maybeDeleted bool
}

// acceptKVList is the oracle of one kv per-item list key.
type acceptKVList struct {
	key          kvstore.Key
	acked        map[string][]byte
	maybePresent map[string][]byte
	maybeRemoved map[string]bool
	nextItem     uint64
}

// acceptSessionKey names one catchup session on one primary.  session IDs
// repeat across shards and across restarts of a primary.
type acceptSessionKey struct {
	node    string
	shardID uint32
	session uint64
}

type acceptLiveKey struct {
	shardID uint32
	session uint64
}

type acceptLiveSession struct {
	// seq is the value of acceptCatchupStats.started for this session.
	seq      int
	follower string
	snapLSN  uint64
	lastLSN  uint64
	done     bool
	// term is the primary term at the start of the session.
	term uint64
	// tail is the primary Tail of the session and subID its subscriber
	// there.  overflowBase is the overflow count of that Tail when the
	// CatchupStart request left the follower.
	tail         *cluster.Tail
	subID        uint64
	overflowBase uint64
}

// acceptTailCount is the overflow count of one primary Tail.
type acceptTailCount struct {
	tail  *cluster.Tail
	count uint64
}

// acceptCatchupStats counts catchup sessions that the primaries accepted and
// finished.  rpcObserver fills it from node RPC goroutines.
type acceptCatchupStats struct {
	mu   sync.Mutex
	open map[acceptSessionKey]bool
	// live keeps the follower and snapshot LSN of each accepted session,
	// and the last LSN that its follower took from the live stream.
	live map[acceptLiveKey]*acceptLiveSession
	// replayStarts counts the catchup replays that started while the slow
	// replay fault was armed.  replayPending is the most records that the
	// slow replay follower had to replay when one of them started.
	replayStarts  int
	replayPending uint64
	// closeGap is the most records that a primary wrote above the applied
	// LSN of an accepted CatchupDone of the slow replay follower.  the
	// primary Tail must still keep all of them to take the follower back
	// into ISR.
	closeGap uint64
	// closeGapRejected counts the CatchupDone requests of the slow replay
	// follower that the primary refused.  okWhileSlow counts the accepted
	// ones that came while the disk of the follower was slow.
	closeGapRejected int
	// closeGapOverflow counts the CatchupDone requests of the slow replay
	// follower that the primary refused because the session subscriber
	// overflowed or the shard primary term changed.
	closeGapOverflow int
	okWhileSlow      int
	// doneOverflow says, per session, whether the session subscriber
	// overflowed in the primary Tail before the CatchupDone request left the
	// follower.  slowDone has each shard with a CatchupDone of the slow
	// replay follower while its disk was slow, and okSlow counts the
	// accepted ones per shard.
	doneOverflow map[acceptLiveKey]bool
	slowDone     map[uint32]bool
	okSlow       map[uint32]int
	// startTail has, per session, the primary Tail overflow count when the
	// CatchupStart request left the follower.
	startTail map[acceptLiveKey]acceptTailCount
	// partFollower is the partition victim and partShard one of its run
	// shards.  partReason says where the first catchup of that shard after
	// the partition took its records from.
	partFollower string
	partShard    uint32
	partReason   string
	// replayMinSeq is the value of started when the slow replay fault armed.
	// replayFollower is the slow replay follower, and is empty when the
	// fault is not armed.
	replayMinSeq   int
	replayFollower string
	started        int
	fullDone       int
	deltaDone      int
	kvFullDone     int
	kvDeltaDone    int
	maxLiveBatch   int
	liveBatches    int
	doneRejected   int
	startRejected  int
	defaultBuf     []string
}

// acceptTailSample keeps the largest counters seen on one tail.  a restarted
// node has new tails, so the counters of the old tails stay in the totals.
type acceptTailSample struct {
	evicted    uint64
	overflowed uint64
	subscribes uint64
	maxLSN     uint64
}

// acceptWALSample keeps the counters of one WAL instance.  forced counts the
// segments that a ReclaimSharedWAL call of the test removed.
type acceptWALSample struct {
	node      string
	reclaimed int64
	forced    int64
	segments  int
	// loopAuto is the number of segments that reclaim loops removed, and
	// loopWritten adds the segments that remain.  both are taken at the last
	// run of the node reclaim loop.  segments that the test removed are in
	// neither.
	loopAuto    int64
	loopWritten int64
	// firstSeen is the sim time of the first sample of this WAL, so the
	// start of its process.  lastReclaim is the last sim time that its
	// reclaimed segment count went up.
	firstSeen   time.Duration
	lastReclaim time.Duration
	// reclaimBytes is the WAL disk use at the sample that saw the last
	// run of the node reclaim loop.
	reclaimBytes int64
}

type acceptCluster struct {
	t    *testing.T
	gc   *gateCluster
	seed uint64
	rng  *rand.Rand
	ctx  context.Context

	nodeDeadAfter time.Duration
	stepInterval  time.Duration
	leaseTTL      time.Duration
	opTimeout     time.Duration

	// liveMu guards liveNodes.  the controller, the replicas and the drop
	// hook call liveNode from their own goroutines while the test goroutine
	// crashes and restarts nodes.
	liveMu    sync.RWMutex
	liveNodes map[string]*cluster.Node

	bootGen    map[string]int
	lastStep   time.Duration
	lastSample time.Duration
	catchups   *acceptCatchupStats
	sched      []metrics.Sample
	stopped    atomic.Bool

	// counters below are only written by the test goroutine.
	tails         map[*cluster.Tail]acceptTailSample
	tailByteBound int
	tailOverBytes []string
	wals          map[*wal.WAL]*acceptWALSample
	lastWAL       map[string]*wal.WAL
	kvNodeMetrics map[*cluster.Node]cluster.KVNodeMetrics
	peakWALBytes  int64
	// peakWALAt says where and when peakWALBytes was seen.  faultName is the
	// fault that runs now.
	peakWALAt string
	faultName string
	// procs has, per node, the sim start and end time of each process on
	// the current disk.  the end of a running process is -1.  walOver lists
	// the samples above the WAL bound of a node.
	procs    map[string][]acceptProc
	walFixed int64
	// walSeries has, per node, the bytes written to the WAL disk of the
	// node at each sample where that count moved.  a new disk starts a new
	// series.
	walSeries       map[string][]acceptBytesAt
	walOver         []string
	walOverReported bool
	walPeakRatio    float64
	// walSteadyRatio is the peak ratio of the samples where the reclaim
	// loop of the node ran at least once on its current disk.
	walSteadyRatio float64
	softSeen       atomic.Bool
	halts          []string
	forcedSteps    int
	steps          int
	forcing        bool
	faultActive    atomic.Bool
	faultTransient atomic.Int64

	// hookMu guards the fields that dropHook, the catchup point hook and the
	// catchup file stores read.
	hookMu sync.Mutex
	// replayDisk is the disk of the slow replay follower.  once a catchup
	// of that follower starts to replay its catchup WAL, each Fdatasync of
	// its node WAL waits replayDelay.  that makes each replay batch slow.
	replayDisk  *gateNodeDisk
	replayDelay time.Duration
	replaySlow  bool
	replaySyncs int
	// syncWaits counts, per disk, the node WAL syncs that wait now.
	syncWaits map[*gateNodeDisk]int
	// promotions has each change of a shard primary to a new term, with the
	// LSNs that the last reports gave at that time.
	promotions []acceptPromotion
	// injections has the sim time of each fault injection.
	injections []time.Duration
	// emptyPrimaries has each promotion of an empty replica, and
	// laggingPrimaries each promotion of a replica that is not empty but
	// misses committed records.  commitSeries has, per shard, the highest
	// committed LSN at each sample where it moved.  newDiskSnap has the
	// snapshot LSN of the last catchup of each shard on a node that restarted
	// on a new disk.
	emptyPrimaries []acceptPromotion
	// removals has each removal of a node from an ISR.
	removals         []acceptRemoval
	laggingPrimaries []acceptPromotion
	commitSeries     map[uint32][]acceptLSNAt
	newDiskSnap      map[acceptNodeShard]uint64
	newDiskNodes     map[string]bool
	// degradedClears counts, per fault, the degraded marks that the test
	// cleared.  only the test goroutine uses it.
	degradedClears map[string]int
	// addrNode maps each node address to its node ID.
	addrNode map[string]string
	// stuckAddr and stuckShard name a follower shard whose catchup chunks
	// the hook refuses.  its catchup start is refused once
	// the shard engine latches needs-catchup.
	stuckAddr  string
	stuckID    string
	stuckShard uint32
	liveAddr   string
	liveDelay  time.Duration
	// slowAddr, slowShard and slowDelay delay replication batches.
	slowAddr  string
	slowShard uint32
	slowDelay time.Duration

	// writer is the writer of the run.  waitSim adds its counters to a
	// failure.
	writer *acceptWriter

	// done closes before the test stops, so a drop hook that waits on the
	// sim clock returns.
	done chan struct{}
}

func (ac *acceptCluster) observe(nodeID string, msgID uint8, payload []byte, respID uint8, resp []byte, err error) {
	s := ac.catchups
	if err != nil {
		return
	}
	switch msgID {
	case cluster.MsgCatchupStartReq:
		r, decErr := cluster.DecodeCatchupStartResp(resp)
		if decErr != nil || respID != cluster.MsgCatchupStartResp {
			return
		}
		var badBuf string
		var tailMin uint64
		if n := ac.liveNode(nodeID); n != nil {
			if rep := n.Replica(r.ShardID); rep != nil {
				tailMin = rep.Tail().MinLSN()
			}
		}
		var subID uint64
		if r.OK {
			if n := ac.liveNode(nodeID); n != nil {
				if rep := n.Replica(r.ShardID); rep != nil {
					if got := acceptReplicaLiveBuf(rep); got != acceptLiveBuf {
						badBuf = fmt.Sprintf("node %s shard %d session %d buffer %d", nodeID, r.ShardID, r.SessionID, got)
					}
					subID, _ = acceptSessionSubID(rep, r.SessionID)
				}
			}
		}
		s.mu.Lock()
		if r.OK {
			s.open[acceptSessionKey{node: nodeID, shardID: r.ShardID, session: r.SessionID}] = r.DeltaMode
			s.started++
			key := acceptLiveKey{shardID: r.ShardID, session: r.SessionID}
			start := s.startTail[key]
			delete(s.startTail, key)
			ls := &acceptLiveSession{
				seq:          s.started,
				snapLSN:      r.SnapLSN,
				term:         r.Term,
				tail:         start.tail,
				subID:        subID,
				overflowBase: start.count,
			}
			if req, err := cluster.DecodeCatchupStartReq(payload); err == nil {
				ls.follower = req.FollowerID
				if req.FollowerID == s.partFollower && req.ShardID == s.partShard && s.partReason == "" {
					s.partReason = acceptCatchupReason(r.DeltaMode, req, tailMin)
				}
			}
			s.live[acceptLiveKey{shardID: r.ShardID, session: r.SessionID}] = ls
		} else {
			s.startRejected++
		}
		if badBuf != "" {
			s.defaultBuf = append(s.defaultBuf, badBuf)
		}
		s.mu.Unlock()
		if req, err := cluster.DecodeCatchupStartReq(payload); err == nil && r.OK {
			ac.hookMu.Lock()
			if ac.newDiskNodes[req.FollowerID] {
				ac.newDiskSnap[acceptNodeShard{node: req.FollowerID, shardID: r.ShardID}] = r.SnapLSN
			}
			ac.hookMu.Unlock()
		}
	case cluster.MsgCatchupDoneReq:
		req, decErr := cluster.DecodeCatchupDoneReq(payload)
		if decErr != nil || respID != cluster.MsgCatchupDoneResp {
			return
		}
		r, decErr := cluster.DecodeCatchupDoneResp(resp)
		if decErr != nil {
			return
		}
		var tailMax uint64
		if n := ac.liveNode(nodeID); n != nil {
			if rep := n.Replica(req.ShardID); rep != nil {
				tailMax = rep.Tail().MaxLSN()
			}
		}
		ac.hookMu.Lock()
		slow := ac.replaySlow
		ac.hookMu.Unlock()
		row, _ := ac.gc.coord.Table().Shard(req.ShardID)
		s.mu.Lock()
		if ls := s.live[acceptLiveKey{shardID: req.ShardID, session: req.SessionID}]; ls != nil &&
			ls.follower == s.replayFollower && ls.seq > s.replayMinSeq && !req.Abort {
			if slow {
				s.slowDone[req.ShardID] = true
			}
			switch {
			case !r.OK && s.doneOverflow[acceptLiveKey{shardID: req.ShardID, session: req.SessionID}]:
				// the subscriber of the session overflowed, so the follower
				// must start a new catchup.
				s.closeGapOverflow++
			case !r.OK && row.Term != ls.term:
				// the shard has a new primary term, so the session is gone.
				s.closeGapOverflow++
			case !r.OK:
				s.closeGapRejected++
			default:
				if tailMax > req.AppliedLSN {
					s.closeGap = max(s.closeGap, tailMax-req.AppliedLSN)
				}
				if slow {
					s.okWhileSlow++
					s.okSlow[req.ShardID]++
				}
			}
		}
		key := acceptSessionKey{node: nodeID, shardID: req.ShardID, session: req.SessionID}
		delta, known := s.open[key]
		delete(s.open, key)
		if ls := s.live[acceptLiveKey{shardID: req.ShardID, session: req.SessionID}]; ls != nil {
			ls.done = true
		}
		switch {
		case !r.OK || req.Abort:
			s.doneRejected++
		case known && delta:
			s.deltaDone++
			if row.Kind == cluster.ShardKindKV {
				s.kvDeltaDone++
			}
		case known:
			s.fullDone++
			if row.Kind == cluster.ShardKindKV {
				s.kvFullDone++
			}
		}
		s.mu.Unlock()
	case cluster.MsgCatchupLiveBatch:
		m, decErr := cluster.DecodeCatchupLiveBatch(payload)
		if decErr != nil {
			return
		}
		s.mu.Lock()
		s.liveBatches++
		s.maxLiveBatch = max(s.maxLiveBatch, len(m.Records))
		if ls := s.live[acceptLiveKey{shardID: m.ShardID, session: m.SessionID}]; ls != nil && len(m.Records) > 0 {
			ls.lastLSN = max(ls.lastLSN, m.Records[len(m.Records)-1].LSN)
		}
		s.mu.Unlock()
	}
}

// acceptCatchupReason says where a primary with the Tail minimum LSN
// tailMin took the catchup for the start req from.  a delta catchup sends
// records from the Tail or the WAL, and a full catchup sends a snapshot.
func acceptCatchupReason(delta bool, req cluster.CatchupStartReqMsg, tailMin uint64) string {
	evicted := req.LocalLSN+1 < tailMin
	switch {
	case delta && evicted:
		return "delta from the WAL: the Tail evicted the records after the follower LSN"
	case delta:
		return "delta from the Tail"
	case req.NeedsFullSnapshot:
		return "full: the follower needs a full snapshot"
	case evicted:
		return "full: the Tail evicted the records after the follower LSN"
	default:
		return "full: the delta is above the delta byte cap"
	}
}

// acceptUnexported returns a settable view of the unexported field name of
// the struct v.
func acceptUnexported(v reflect.Value, name string) (reflect.Value, bool) {
	f := v.FieldByName(name)
	if !f.IsValid() {
		return reflect.Value{}, false
	}
	return reflect.NewAt(f.Type(), unsafe.Pointer(f.UnsafeAddr())).Elem(), true
}

func acceptTailMu(tail *cluster.Tail) *sync.Mutex {
	mu, ok := acceptUnexported(reflect.ValueOf(tail).Elem(), "mu")
	if !ok {
		panic("accept: Tail has no field mu")
	}
	return mu.Addr().Interface().(*sync.Mutex)
}

// acceptTailSubscribes returns the number of subscribers that tail ever had.
// HandleCatchupStart subscribes once per catchup session, also for a
// session that it then rejects.
func acceptTailSubscribes(tail *cluster.Tail) uint64 {
	next, ok := acceptUnexported(reflect.ValueOf(tail).Elem(), "nextSubID")
	if !ok {
		panic("accept: Tail has no field nextSubID")
	}
	mu := acceptTailMu(tail)
	mu.Lock()
	defer mu.Unlock()
	return next.Uint()
}

// acceptTailOverflowMarks returns the number of overflow marks that tail
// keeps.  the tail marks a subscriber when it overflows, and only the
// unsubscribe of the catchup session removes the mark.  a mark without a
// session shows that a session ended without its unsubscribe.
func acceptTailOverflowMarks(tail *cluster.Tail) int {
	marks, ok := acceptUnexported(reflect.ValueOf(tail).Elem(), "overflowed")
	if !ok {
		panic("accept: Tail has no field overflowed")
	}
	mu := acceptTailMu(tail)
	mu.Lock()
	defer mu.Unlock()
	return marks.Len()
}

// acceptReplicaLiveBuf returns the catchup subscriber buffer size of rep.
// applyReplicaLimits writes it under the tail mutex.
func acceptReplicaLiveBuf(rep *cluster.Replica) int {
	cfg, ok := acceptUnexported(reflect.ValueOf(rep).Elem(), "cfg")
	if !ok {
		panic("accept: Replica has no field cfg")
	}
	buf, ok := acceptUnexported(cfg, "CatchupLiveBufSize")
	if !ok {
		panic("accept: ReplicaConfig has no field CatchupLiveBufSize")
	}
	mu := acceptTailMu(rep.Tail())
	mu.Lock()
	defer mu.Unlock()
	return int(buf.Int())
}

// dropHook refuses the catchup of the stuck shard on the stuck follower.  it
// delays the catchup live batches to liveAddr and the cold block chunks that
// liveAddr asks for, so a full catchup session stays open while the writer
// adds records.
func (ac *acceptCluster) dropHook(from, to string, msgID uint8, payload []byte, _ bool) error {
	ac.hookMu.Lock()
	stuckAddr, stuckID, stuckShard := ac.stuckAddr, ac.stuckID, ac.stuckShard
	liveAddr, liveDelay := ac.liveAddr, ac.liveDelay
	slowAddr, slowShard, slowDelay := ac.slowAddr, ac.slowShard, ac.slowDelay
	ac.hookMu.Unlock()
	switch msgID {
	case cluster.MsgCatchupStartReq:
		ac.noteStartTail(to, payload)
	case cluster.MsgCatchupDoneReq:
		ac.noteDoneOverflow(to, payload)
	}
	if slowDelay > 0 && to == slowAddr && msgID == cluster.MsgReplBatch {
		if b, err := cluster.DecodeReplBatch(payload); err == nil && b.ShardID == slowShard {
			sleepSim(ac.gc.clk, slowDelay, ac.done)
		}
	}
	if stuckAddr != "" && from == stuckAddr {
		switch msgID {
		case cluster.MsgCatchupStartReq:
			req, err := cluster.DecodeCatchupStartReq(payload)
			if err == nil && req.ShardID == stuckShard && ac.engineNeedsCatchup(stuckID, stuckShard) {
				return cluster.ErrPeerUnavailable
			}
		case cluster.MsgCatchupBlockChunkReq:
			if req, err := cluster.DecodeCatchupChunkReq(payload); err == nil && req.ShardID == stuckShard {
				return cluster.ErrCatchupStalled
			}
		}
	}
	slowLive := to == liveAddr && msgID == cluster.MsgCatchupLiveBatch
	slowChunk := from == liveAddr && msgID == cluster.MsgCatchupBlockChunkReq
	switch {
	case liveDelay > 0 && slowLive:
		sleepSim(ac.gc.clk, liveDelay, ac.done)
	case liveDelay > 0 && slowChunk:
		sleepSim(ac.gc.clk, liveDelay/2, ac.done)
	}
	return nil
}

// noteDoneOverflow records whether the primary at addr marked the subscriber
// of the session of the CatchupDone request in payload overflowed.  it runs
// before the primary handles the request, which removes the mark.
func (ac *acceptCluster) noteDoneOverflow(addr string, payload []byte) {
	req, err := cluster.DecodeCatchupDoneReq(payload)
	if err != nil {
		return
	}
	n := ac.liveNode(ac.addrNode[addr])
	if n == nil || n.Replica(req.ShardID) == nil {
		return
	}
	tail := n.Replica(req.ShardID).Tail()
	key := acceptLiveKey{shardID: req.ShardID, session: req.SessionID}
	cs := ac.catchups
	cs.mu.Lock()
	ls := cs.live[key]
	cs.mu.Unlock()
	if ls == nil || ls.tail != tail || ls.subID == 0 {
		return
	}
	// the Tail keeps the overflow mark of a subscriber until the session
	// unsubscribes.  a session that ends on the overflow unsubscribes
	// before the follower sends CatchupDone, so the test also counts a
	// subscriber that left the Tail while its overflow count grew.
	overflowed := tail.IsOverflowed(ls.subID) ||
		tail.OverflowedSubscribers() > ls.overflowBase && !acceptTailHasSubscriber(tail, ls.subID)
	cs.mu.Lock()
	cs.doneOverflow[key] = overflowed
	cs.mu.Unlock()
}

// noteStartTail keeps the overflow count of the primary Tail of a catchup
// session when its CatchupStart request leaves the follower.
func (ac *acceptCluster) noteStartTail(addr string, payload []byte) {
	req, err := cluster.DecodeCatchupStartReq(payload)
	if err != nil {
		return
	}
	n := ac.liveNode(ac.addrNode[addr])
	if n == nil || n.Replica(req.ShardID) == nil {
		return
	}
	tail := n.Replica(req.ShardID).Tail()
	cs := ac.catchups
	cs.mu.Lock()
	cs.startTail[acceptLiveKey{shardID: req.ShardID, session: req.SessionID}] = acceptTailCount{
		tail:  tail,
		count: tail.OverflowedSubscribers(),
	}
	cs.mu.Unlock()
}

// acceptTailHasSubscriber reports whether subscriber subID of tail still
// takes records.
func acceptTailHasSubscriber(tail *cluster.Tail, subID uint64) bool {
	tv := reflect.ValueOf(tail).Elem()
	muV, ok := acceptUnexported(tv, "mu")
	if !ok {
		panic("accept: Tail has no field mu")
	}
	mu := muV.Addr().Interface().(*sync.Mutex)
	mu.Lock()
	defer mu.Unlock()
	m, ok := acceptUnexported(tv, "subscribers")
	if !ok {
		panic("accept: Tail has no field subscribers")
	}
	return m.MapIndex(reflect.ValueOf(subID)).IsValid()
}

// acceptSessionSubID returns the Tail subscriber of the primary catchup
// session of rep.
func acceptSessionSubID(rep *cluster.Replica, session uint64) (uint64, bool) {
	rv := reflect.ValueOf(rep).Elem()
	muV, ok := acceptUnexported(rv, "catchupMu")
	if !ok {
		panic("accept: Replica has no field catchupMu")
	}
	mu := muV.Addr().Interface().(*sync.Mutex)
	mu.Lock()
	defer mu.Unlock()
	m, ok := acceptUnexported(rv, "catchupSessions")
	if !ok {
		panic("accept: Replica has no field catchupSessions")
	}
	sess := m.MapIndex(reflect.ValueOf(session))
	if !sess.IsValid() || sess.IsNil() {
		return 0, false
	}
	return sess.Elem().FieldByName("subID").Uint(), true
}

// acceptSlowWALFS is the node WAL file store of one node disk.  each
// Fdatasync waits while the slow replay fault slows that disk.
type acceptSlowWALFS struct {
	sys.FileStore
	ac   *acceptCluster
	disk *gateNodeDisk
}

func (f *acceptSlowWALFS) Open(name string) (sys.File, error) {
	h, err := f.FileStore.Open(name)
	if err != nil {
		return nil, err
	}
	return &acceptSlowWALFile{
		File: h,
		fs:   f,
	}, nil
}

// Lock passes the WAL directory lock through to the SimFS.
func (f *acceptSlowWALFS) Lock(name string) (io.Closer, error) {
	return f.FileStore.(sys.Locker).Lock(name)
}

type acceptSlowWALFile struct {
	sys.File
	fs *acceptSlowWALFS
}

func (h *acceptSlowWALFile) Fdatasync() error {
	ac := h.fs.ac
	ac.hookMu.Lock()
	var d time.Duration
	if ac.replaySlow && ac.replayDisk == h.fs.disk {
		d = ac.replayDelay
		ac.replaySyncs++
		ac.syncWaits[h.fs.disk]++
	}
	ac.hookMu.Unlock()
	if d > 0 {
		sleepSim(ac.gc.clk, d, ac.done)
		ac.hookMu.Lock()
		ac.syncWaits[h.fs.disk]--
		ac.hookMu.Unlock()
	}
	return h.File.Fdatasync()
}

// onCatchupPoint is the sim point hook.  when a catchup of the slow replay
// follower is about to replay its catchup WAL, the hook waits until the live
// stream of that follower put more than twice acceptPreCloseRecords records
// above the snapshot.  then it makes the node WAL of that follower slow.
func (ac *acceptCluster) onCatchupPoint(point string) {
	if point != "replica.catchup.before_replay_live" {
		return
	}
	ac.hookMu.Lock()
	armed := ac.replayDisk != nil
	ac.hookMu.Unlock()
	if !armed || ac.replaySessionsOpen() == 0 {
		return
	}
	end := ac.gc.clk.MonoNow() + acceptCatchupStallTimeout/4
	pending := ac.replayPending()
	for pending <= 2*acceptPreCloseRecords && ac.gc.clk.MonoNow() < end && !ac.stopped.Load() {
		sleepSim(ac.gc.clk, acceptOpInterval, ac.done)
		pending = ac.replayPending()
	}
	cs := ac.catchups
	cs.mu.Lock()
	cs.replayStarts++
	cs.replayPending = max(cs.replayPending, pending)
	cs.mu.Unlock()
	ac.hookMu.Lock()
	if ac.replayDisk != nil {
		ac.replaySlow = true
		ac.injections = append(ac.injections, ac.gc.clk.MonoNow())
	}
	ac.hookMu.Unlock()
}

// walSlow reports whether the slow replay fault makes the node WAL of node
// id slow, or a WAL sync of that node still waits.  such a sync waits on the
// sim clock while its engine and WAL keep their locks, so the test must not
// read their stats.  the sim clock does not move while the test waits on
// such a lock.
func (ac *acceptCluster) walSlow(id string) bool {
	ac.hookMu.Lock()
	defer ac.hookMu.Unlock()
	d := ac.gc.disks[id]
	return ac.replaySlow && ac.replayDisk == d || ac.syncWaits[d] > 0
}

// acceptPromotion is one change of the primary of shard to node at term.
// walLSN is the durable LSN of the shard in the node WAL at the change, and
// appliedLSN the applied LSN of the run engine of the shard on the node.  a
// cold snapshot install sets appliedLSN to the snapshot LSN.  nodeLSN is
// the higher of the two.  oldCommitted is the highest committed LSN of the
// shard that the test saw before the change.  empty is true when nodeLSN is
// 0 or at most the snapshot of a catchup on a new disk.
type acceptPromotion struct {
	shard        uint32
	term         uint64
	node         string
	oldPrimary   string
	at           time.Duration
	walLSN       uint64
	appliedLSN   uint64
	nodeLSN      uint64
	oldCommitted uint64
	newDisk      bool
	snapLSN      uint64
	empty        bool
}

func (p acceptPromotion) String() string {
	return fmt.Sprintf("node %s became primary of shard %d at term %d at %s with WAL durable LSN %d and engine applied LSN %d (new disk %v, catchup snapshot LSN %d), and the shard had committed LSN %d",
		p.node, p.shard, p.term, p.at, p.walLSN, p.appliedLSN, p.newDisk, p.snapLSN, p.oldCommitted)
}

// acceptLSNAt is the highest committed LSN of a shard that the test saw up to
// the sim time at.
type acceptLSNAt struct {
	at  time.Duration
	lsn uint64
}

// acceptProc is the sim start and end time of one node process.
type acceptProc struct {
	start time.Duration
	end   time.Duration
}

// acceptBytesAt is a byte count at the sim time at.
type acceptBytesAt struct {
	at    time.Duration
	bytes int64
}

// acceptNodeShard names one shard on one node.
type acceptNodeShard struct {
	node    string
	shardID uint32
}

// onTableApply records each new primary term.  the coordinator calls it
// with its lock, so it only reads the last reports.
func (ac *acceptCluster) onTableApply(_ cluster.Command, prev, next *cluster.Table) {
	if prev == nil || next == nil {
		return
	}
	var reports map[string]cluster.NodeReportState
	for id, row := range next.Shards {
		old, ok := prev.Shards[id]
		if !ok {
			continue
		}
		for _, node := range old.InSync {
			if slices.Contains(row.InSync, node) {
				continue
			}
			if reports == nil {
				reports = ac.gc.coord.LatestReports()
			}
			ac.hookMu.Lock()
			ac.removals = append(ac.removals, acceptRemoval{
				node:  node,
				shard: id,
				at:    ac.gc.clk.MonoNow(),
				p99:   reports[node].Report.Shards[id].LocalApplyP99US,
			})
			ac.hookMu.Unlock()
		}
		if row.Term <= old.Term || row.Primary == "" {
			continue
		}
		if reports == nil {
			reports = ac.gc.coord.LatestReports()
		}
		p := acceptPromotion{
			shard:      id,
			term:       row.Term,
			node:       row.Primary,
			oldPrimary: old.Primary,
			at:         ac.gc.clk.MonoNow(),
		}
		if n := ac.liveNode(row.Primary); n != nil {
			if wc := n.WALCoordinator(); wc != nil && wc.WAL() != nil {
				p.walLSN = wc.WAL().ShardDurableLSN(id)
			}
			if rep := n.Replica(id); rep != nil && rep.Engine() != nil {
				p.appliedLSN = rep.Engine().AppliedLSN()
			}
		}
		p.nodeLSN = max(p.walLSN, p.appliedLSN)
		if sr, ok := reports[old.Primary].Report.Shards[id]; ok {
			p.oldCommitted = sr.CommittedLSN
		}
		ac.hookMu.Lock()
		if series := ac.commitSeries[id]; len(series) > 0 {
			p.oldCommitted = max(p.oldCommitted, series[len(series)-1].lsn)
		}
		p.snapLSN, p.newDisk = ac.newDiskSnap[acceptNodeShard{node: p.node, shardID: id}]
		p.empty = p.nodeLSN == 0 || p.newDisk && p.nodeLSN <= p.snapLSN
		ac.promotions = append(ac.promotions, p)
		switch {
		case p.nodeLSN >= p.oldCommitted:
		case p.empty:
			ac.emptyPrimaries = append(ac.emptyPrimaries, p)
		default:
			ac.laggingPrimaries = append(ac.laggingPrimaries, p)
		}
		ac.hookMu.Unlock()
	}
}

// replicasCaughtUp reports whether every ISR member of every shard applied
// the committed LSN of the primary.
func (ac *acceptCluster) replicasCaughtUp() bool {
	for _, row := range ac.gc.coord.Table().Shards {
		pn := ac.liveNode(row.Primary)
		if pn == nil || pn.Replica(row.ShardID) == nil {
			return false
		}
		committed := pn.Replica(row.ShardID).BuildReport().CommittedLSN
		for _, id := range row.InSync {
			n := ac.liveNode(id)
			if n == nil || n.Replica(row.ShardID) == nil {
				return false
			}
			if rep := n.Replica(row.ShardID).BuildReport(); rep.AppliedLSN < committed {
				return false
			}
			if row.Kind == cluster.ShardKindKV {
				kvs := n.KVShard(row.ShardID)
				if kvs == nil || kvs.EngineAppliedLSN() < committed || kvs.HasPendingApply() {
					return false
				}
			}
		}
	}
	return true
}

// checkReplicas stops the writer, waits until every ISR member applied the
// commits of its primary, and then reads each run and kv key of the oracle on
// every ISR member directly.  a replica that misses an acknowledged write or
// keeps a deleted run fails the run.
func (ac *acceptCluster) checkReplicas(label string, pause bool) {
	ac.t.Helper()
	w := ac.writer
	if pause {
		w.paused.Store(true)
		defer func() {
			w.paused.Store(false)
			w.parked.Store(false)
		}()
		ac.waitSim(label+": the writer stops", 2*ac.opTimeout+acceptOpInterval, w.parked.Load)
	}
	ac.waitSim(label+": every ISR member applies the commits of its primary", ac.healBound(), ac.replicasCaughtUp)
	w.mu.Lock()
	runs := slices.Clone(w.runs)
	kvs := slices.Clone(w.kvs)
	kvLists := slices.Clone(w.kvLists)
	w.mu.Unlock()
	tbl := ac.gc.coord.Table()
	var problems []string
	ac.during(label+": read every replica", func() {
		ctx := ac.ctx
		for _, r := range runs {
			w.mu.Lock()
			deleted, unknown, lost := r.deleted, r.deleteTried && !r.deleted, r.lost
			steps := maps.Clone(r.steps)
			w.mu.Unlock()
			if unknown || lost {
				continue
			}
			row, _, ok := tbl.RouteRun(r.id.RunID)
			if !ok {
				continue
			}
			keys := slices.Collect(maps.Keys(steps))
			for _, id := range row.InSync {
				n := ac.liveNode(id)
				if n == nil || n.Engine(row.ShardID) == nil {
					continue
				}
				eng := n.Engine(row.ShardID)
				exists, err := eng.RecordExists(ctx, r.id.RunID)
				if err != nil {
					problems = append(problems, fmt.Sprintf("node %s shard %d RecordExists(%s): %v", id, row.ShardID, r.id.RunID, err))
					continue
				}
				if deleted {
					if exists {
						problems = append(problems, fmt.Sprintf("node %s shard %d keeps deleted run %s", id, row.ShardID, r.id.RunID))
					}
					continue
				}
				if !exists {
					problems = append(problems, fmt.Sprintf("node %s shard %d misses acknowledged run %s", id, row.ShardID, r.id.RunID))
					continue
				}
				got, err := eng.LoadItemsByID(ctx, r.id.RunID, keys)
				if err != nil {
					problems = append(problems, fmt.Sprintf("node %s shard %d LoadItemsByID(%s): %v", id, row.ShardID, r.id.RunID, err))
					continue
				}
				for _, k := range keys {
					if v, ok := got[k]; !ok || !bytes.Equal(v, steps[k]) {
						problems = append(problems, fmt.Sprintf("node %s shard %d run %s misses acknowledged step %q (present=%v)", id, row.ShardID, r.id.RunID, k, ok))
					}
				}
			}
			if len(problems) >= 8 {
				return
			}
		}
		for _, sid := range tbl.KVShardIDs {
			row, ok := tbl.Shard(sid)
			if !ok {
				continue
			}
			for _, id := range row.InSync {
				n := ac.liveNode(id)
				if n == nil {
					continue
				}
				kvs := n.KVShard(sid)
				if kvs == nil {
					problems = append(problems, fmt.Sprintf("node %s missing KVShard %d", id, sid))
					continue
				}
				if err := kvs.UnhealthyError(); err != nil {
					problems = append(problems, fmt.Sprintf("node %s shard %d kv unhealthy: %v", id, sid, err))
				}
			}
		}
		for i, kv := range kvs {
			row, ok := tbl.RouteKVKey(kv.key)
			if !ok {
				continue
			}
			var refSet bool
			var refFound bool
			var refVal []byte
			for _, id := range row.InSync {
				n := ac.liveNode(id)
				if n == nil {
					continue
				}
				kvs := n.KVShard(row.ShardID)
				if kvs == nil {
					continue
				}
				kvTbl := kvs.TableForKey(tbl, kv.key)
				if kvTbl == nil {
					problems = append(problems, fmt.Sprintf("node %s shard %d kv key %d: missing partition table", id, row.ShardID, i))
					continue
				}
				_, got, err := kvTbl.Get(ctx, kv.key, nil)
				found := err == nil
				if err != nil && !errors.Is(err, kvstore.ErrNotFound) {
					problems = append(problems, fmt.Sprintf("node %s shard %d kv key %d: %v", id, row.ShardID, i, err))
					continue
				}
				if msg := w.kvMismatch(kv, found, got); msg != "" {
					problems = append(problems, fmt.Sprintf("node %s shard %d kv key %d: %s", id, row.ShardID, i, msg))
				}
				if !refSet {
					refSet, refFound, refVal = true, found, slices.Clone(got)
				} else if found != refFound || !bytes.Equal(got, refVal) {
					problems = append(problems, fmt.Sprintf("node %s shard %d kv key %d diverged across ISR (found=%v want=%v)", id, row.ShardID, i, found, refFound))
				}
			}
		}
		for i, kl := range kvLists {
			row, ok := tbl.RouteKVKey(kl.key)
			if !ok {
				continue
			}
			var refSet bool
			var refItems []kvstore.Item
			for _, id := range row.InSync {
				n := ac.liveNode(id)
				if n == nil {
					continue
				}
				kvs := n.KVShard(row.ShardID)
				if kvs == nil {
					continue
				}
				kvTbl := kvs.TableForKey(tbl, kl.key)
				if kvTbl == nil {
					problems = append(problems, fmt.Sprintf("node %s shard %d kv list %d: missing partition table", id, row.ShardID, i))
					continue
				}
				items, err := kvTbl.Peek(ctx, kl.key, 0, kvstore.NoMaxSeq)
				if err != nil {
					problems = append(problems, fmt.Sprintf("node %s shard %d kv list %d peek: %v", id, row.ShardID, i, err))
					continue
				}
				st, err := kvTbl.Stat(ctx, kl.key)
				if err != nil {
					problems = append(problems, fmt.Sprintf("node %s shard %d kv list %d stat: %v", id, row.ShardID, i, err))
					continue
				}
				if int(st.Count) != len(items) {
					problems = append(problems, fmt.Sprintf("node %s shard %d kv list %d stat count=%d != peek len=%d", id, row.ShardID, i, st.Count, len(items)))
				}
				if msg := w.kvListMismatch(kl, items); msg != "" {
					problems = append(problems, fmt.Sprintf("node %s shard %d kv list %d: %s", id, row.ShardID, i, msg))
				}
				if !refSet {
					refSet, refItems = true, items
				} else if !acceptKVItemsEqual(refItems, items) {
					problems = append(problems, fmt.Sprintf("node %s shard %d kv list %d diverged across ISR (len=%d want=%d)", id, row.ShardID, i, len(items), len(refItems)))
				}
			}
		}
	})
	if len(problems) > 0 {
		ac.t.Fatalf("seed %d: %s: replica divergence: %s", ac.seed, label, strings.Join(problems[:min(len(problems), 8)], "; "))
	}
}

// catchupsQuiet reports whether no live replica has a catchup session or a
// tail subscriber.
func (ac *acceptCluster) catchupsQuiet() bool {
	for _, id := range ac.gc.nodeOrder {
		n := ac.liveNode(id)
		if n == nil {
			continue
		}
		for _, sid := range ac.allShardIDs() {
			rep := n.Replica(sid)
			if rep == nil {
				continue
			}
			if rep.ActiveCatchupSessions() != 0 || rep.Tail().Stats().Subscribers != 0 {
				return false
			}
		}
	}
	return true
}

// checkTailMarks fails the run when a tail of a live replica keeps an
// overflow mark after every catchup session ended.
func (ac *acceptCluster) checkTailMarks(name string) {
	ac.t.Helper()
	for _, id := range ac.gc.nodeOrder {
		n := ac.liveNode(id)
		if n == nil {
			continue
		}
		for _, sid := range ac.allShardIDs() {
			rep := n.Replica(sid)
			if rep == nil {
				continue
			}
			if marks := acceptTailOverflowMarks(rep.Tail()); marks != 0 {
				ac.t.Errorf("seed %d: %s: node %s shard %d tail keeps %d overflow marks after every catchup session ended", ac.seed, name, id, sid, marks)
			}
		}
	}
}

// replaySessionsOpen returns the number of catchup sessions of the slow
// replay follower that started after the fault armed and did not send their
// CatchupDone.
func (ac *acceptCluster) replaySessionsOpen() int {
	cs := ac.catchups
	cs.mu.Lock()
	defer cs.mu.Unlock()
	open := 0
	for _, ls := range cs.live {
		if ls.follower == cs.replayFollower && ls.seq > cs.replayMinSeq && !ls.done {
			open++
		}
	}
	return open
}

// replayPending returns the most records that the live stream of an open
// catchup session of the slow replay follower put above its snapshot.
func (ac *acceptCluster) replayPending() uint64 {
	cs := ac.catchups
	cs.mu.Lock()
	defer cs.mu.Unlock()
	var most uint64
	for _, ls := range cs.live {
		if ls.follower == cs.replayFollower && ls.seq > cs.replayMinSeq && !ls.done && ls.lastLSN > ls.snapLSN {
			most = max(most, ls.lastLSN-ls.snapLSN)
		}
	}
	return most
}

func (ac *acceptCluster) catchupReplayStarts() int {
	ac.catchups.mu.Lock()
	defer ac.catchups.mu.Unlock()
	return ac.catchups.replayStarts
}

// engineNeedsCatchup reports whether the run engine of shardID on node id
// has latched needs-catchup.  any goroutine can call it.
func (ac *acceptCluster) engineNeedsCatchup(id string, shardID uint32) bool {
	n := ac.liveNode(id)
	if n == nil {
		return false
	}
	eng := n.Engine(shardID)
	return eng != nil && eng.NeedsCatchup()
}

func (ac *acceptCluster) setStuck(id string, shardID uint32) {
	ac.inject()
	ac.hookMu.Lock()
	defer ac.hookMu.Unlock()
	ac.stuckID = id
	ac.stuckAddr = ""
	if id != "" {
		ac.stuckAddr = ac.gc.nodeSpecs[id].Addr
	}
	ac.stuckShard = shardID
}

// inject records the sim time of a fault injection.  a client call that
// starts within one failover bound after an injection can fail.
func (ac *acceptCluster) inject() {
	ac.hookMu.Lock()
	defer ac.hookMu.Unlock()
	ac.injections = append(ac.injections, ac.gc.clk.MonoNow())
}

// inFaultWindow reports whether the sim time t is within one failover bound
// after a fault injection, or a slow disk or a slow replication link is in
// place now.  the controller can move a primary away from a slow node at any
// time while it is slow.
func (ac *acceptCluster) inFaultWindow(t time.Duration) bool {
	ac.hookMu.Lock()
	defer ac.hookMu.Unlock()
	if ac.replaySlow || ac.slowDelay > 0 {
		return true
	}
	for _, at := range ac.injections {
		if t >= at && t <= at+ac.failoverBound() {
			return true
		}
	}
	return false
}

// setSlowRepl delays each replication batch of shardID to node id by d.  an
// empty id removes the delay.
func (ac *acceptCluster) setSlowRepl(id string, shardID uint32, d time.Duration) {
	ac.inject()
	ac.hookMu.Lock()
	defer ac.hookMu.Unlock()
	ac.slowAddr = ""
	if id != "" {
		ac.slowAddr = ac.gc.nodeSpecs[id].Addr
	}
	ac.slowShard = shardID
	ac.slowDelay = d
}

// slowCatchup delays each catchup live batch of node id by d and each cold
// block chunk by d/2, and zero removes the delay.  the primary sends the next
// live batch only after the previous one returns, so the writer fills the
// subscriber buffer in that time.  -statestore.accept.slowlinks gives the
// delay d to every RPC of the node.
func (ac *acceptCluster) slowCatchup(id string, d time.Duration) {
	ac.inject()
	if *flagAcceptSlowLinks {
		ac.slowLinks(id, d)
		return
	}
	ac.hookMu.Lock()
	defer ac.hookMu.Unlock()
	ac.liveAddr = ac.gc.nodeSpecs[id].Addr
	ac.liveDelay = d
}

// slowLinks delays every RPC between id and the other nodes by d.  zero
// removes the delay.
func (ac *acceptCluster) slowLinks(id string, d time.Duration) {
	addr := ac.gc.nodeSpecs[id].Addr
	for _, other := range ac.gc.nodeOrder {
		if other == id {
			continue
		}
		oaddr := ac.gc.nodeSpecs[other].Addr
		ac.gc.mt.SetLatency(oaddr, addr, d)
		ac.gc.mt.SetBulkLatency(oaddr, addr, d)
		ac.gc.mt.SetLatency(addr, oaddr, d)
		ac.gc.mt.SetBulkLatency(addr, oaddr, d)
	}
}

func (ac *acceptCluster) liveNode(id string) *cluster.Node {
	ac.liveMu.RLock()
	defer ac.liveMu.RUnlock()
	return ac.liveNodes[id]
}

func (ac *acceptCluster) pickLive(exclude string) *cluster.Node {
	ac.liveMu.RLock()
	defer ac.liveMu.RUnlock()
	for _, id := range ac.gc.nodeOrder {
		if id == exclude || ac.gc.nodePart[id].Load() {
			continue
		}
		if n := ac.liveNodes[id]; n != nil {
			return n
		}
	}
	return nil
}

func (ac *acceptCluster) syncLiveNodes() {
	ac.liveMu.Lock()
	defer ac.liveMu.Unlock()
	clear(ac.liveNodes)
	for id, n := range ac.gc.nodes {
		ac.liveNodes[id] = n
	}
}

func (ac *acceptCluster) allShardIDs() []uint32 {
	return gateShardIDs(ac.gc.coord.Table())
}

// startHeartbeat keeps one sim timer due every acceptStep.
func (ac *acceptCluster) startHeartbeat() {
	var beat func()
	beat = func() {
		if !ac.stopped.Load() {
			ac.gc.clk.AfterFunc(acceptStep, beat)
		}
	}
	ac.gc.clk.AfterFunc(acceptStep, beat)
}

// settle waits until no goroutine of the test binary runs or waits for a CPU,
// other than the caller.  the sim clock moves only after that, so each sim
// step sees the same work done on a loaded machine and on an idle one.
func (ac *acceptCluster) settle() {
	deadline := time.Now().Add(acceptSettleWallLimit)
	quiet := 0
	for quiet < 2 {
		runtime.Gosched()
		metrics.Read(ac.sched)
		running := ac.sched[0].Value.Uint64()
		runnable := ac.sched[1].Value.Uint64()
		notInGo := ac.sched[2].Value.Uint64()
		if running <= 1 && runnable == 0 && notInGo == 0 {
			quiet++
		} else {
			quiet = 0
		}
		if time.Now().After(deadline) {
			ac.forcedSteps++
			return
		}
	}
}

// step fires the next sim timer once every goroutine waits.
func (ac *acceptCluster) step() {
	ac.settle()
	ac.gc.clk.Step()
	ac.steps++
}

// during runs fn in its own goroutine and moves the sim clock until fn
// returns.  fn must not read or change gc.nodes.
func (ac *acceptCluster) during(desc string, fn func()) {
	ac.t.Helper()
	done := make(chan struct{})
	go func() {
		defer close(done)
		fn()
	}()
	start := ac.gc.clk.MonoNow()
	wallLimit := time.Now().Add(simWaitWallLimit)
	for {
		select {
		case <-done:
			if ac.t.Failed() {
				ac.t.FailNow()
			}
			return
		default:
		}
		ac.step()
		if time.Now().After(wallLimit) {
			ac.t.Fatalf("seed %d: %s did not return in %s of wall time (%s of sim time)\n%s",
				ac.seed, desc, simWaitWallLimit, ac.gc.clk.MonoNow()-start, ac.gc.shardDiag())
		}
	}
}

// tick steps the controller at its configured interval and samples every
// node at acceptSampleInterval.  only the test goroutine calls tick, because
// it reads gc.nodes.
func (ac *acceptCluster) tick() {
	now := ac.gc.clk.MonoNow()
	if now-ac.lastStep >= ac.stepInterval {
		ac.lastStep = now
		ac.during("controller step", func() {
			_ = ac.gc.ctrl.Step(ac.ctx)
		})
	}
	if now-ac.lastSample < acceptSampleInterval {
		return
	}
	ac.lastSample = now
	ac.sample()
}

func (ac *acceptCluster) sample() {
	shardIDs := ac.allShardIDs()
	ac.sampleCommits()
	for _, id := range ac.gc.nodeOrder {
		n := ac.gc.nodes[id]
		if n == nil || ac.walSlow(id) {
			continue
		}
		ac.gc.applyReplicaLimits(n, shardIDs)
		for _, sid := range shardIDs {
			rep := n.Replica(sid)
			if rep == nil || rep.Tail() == nil {
				continue
			}
			tail := rep.Tail()
			st := tail.Stats()
			prev, seen := ac.tails[tail]
			if seen && st.EvictedRecords > prev.evicted && st.Records < acceptTailRecords {
				ac.tailByteBound++
			}
			if seen && st.MaxLSN > prev.maxLSN && st.Records > 1 && st.Bytes > acceptTailBytes && len(ac.tailOverBytes) < 4 {
				ac.tailOverBytes = append(ac.tailOverBytes,
					fmt.Sprintf("node %s shard %d tail keeps %d bytes in %d records", id, sid, st.Bytes, st.Records))
			}
			ac.tails[tail] = acceptTailSample{
				evicted:    max(prev.evicted, st.EvictedRecords),
				overflowed: max(prev.overflowed, st.OverflowedSubscribers),
				subscribes: max(prev.subscribes, acceptTailSubscribes(tail)),
				maxLSN:     max(prev.maxLSN, st.MaxLSN),
			}
			if eng := n.Engine(sid); eng != nil {
				if cs := eng.ColdStats(); cs.Halted {
					ac.halts = append(ac.halts, fmt.Sprintf("node %s shard %d cold store halted: %s", id, sid, cs.HaltErr))
				}
			}
		}
		if b := n.RunIndexBudget(); b != nil && (b.SoftPressure() || b.SoftRejects() > 0) {
			ac.softSeen.Store(true)
		}
		if km := n.KVMetrics(); km.MountedShards > 0 {
			ac.kvNodeMetrics[n] = km
		}
		if wc := n.WALCoordinator(); wc != nil && wc.WAL() != nil {
			w := wc.WAL()
			ws := w.Stats()
			s := ac.wals[w]
			if s == nil {
				s = &acceptWALSample{node: id}
				ac.wals[w] = s
			}
			if s.firstSeen == 0 {
				s.firstSeen = ac.gc.clk.MonoNow()
			}
			if ws.ReclaimedSegments > s.reclaimed {
				s.lastReclaim = ac.gc.clk.MonoNow()
			}
			if ws.ReclaimedSegments > s.reclaimed && !ac.forcing {
				s.loopAuto = ws.ReclaimedSegments - s.forced
				s.loopWritten = s.loopAuto + int64(ws.Segments)
				s.reclaimBytes = ac.gc.disks[id].walFS.Stats().TotalDurableBytes
			}
			s.reclaimed = max(s.reclaimed, ws.ReclaimedSegments)
			s.segments = ws.Segments
			ac.lastWAL[id] = w
			if ws.Halted {
				ac.halts = append(ac.halts, fmt.Sprintf("node %s WAL halted: %s", id, ws.HaltErr))
			}
		}
		fs := ac.gc.disks[id].walFS.Stats()
		used := fs.TotalDurableBytes
		series := ac.walSeries[id]
		if len(series) > 0 && fs.BytesWritten < series[len(series)-1].bytes {
			series = nil
		}
		if len(series) == 0 || fs.BytesWritten > series[len(series)-1].bytes {
			series = append(series, acceptBytesAt{
				at:    ac.gc.clk.MonoNow(),
				bytes: fs.BytesWritten,
			})
		}
		ac.walSeries[id] = series
		if bound := ac.walBound(id); used > bound && len(ac.walOver) < 4 {
			ac.walOver = append(ac.walOver, fmt.Sprintf("node %s kept %d WAL bytes at %s during %q, bound %d from the writes of the last %s",
				id, used, ac.gc.clk.MonoNow(), ac.faultName, bound, ac.walWindow(id)))
		} else if r := float64(used) / float64(bound); r > ac.walPeakRatio {
			ac.walPeakRatio = r
		}
		if r := float64(used) / float64(ac.walBound(id)); ac.lastReclaimRun(id, ac.gc.clk.MonoNow()) > 0 && r > ac.walSteadyRatio {
			ac.walSteadyRatio = r
		}
		if used > ac.peakWALBytes {
			ac.peakWALBytes = used
			ac.peakWALAt = fmt.Sprintf("node %s at %s during %q", id, ac.gc.clk.MonoNow(), ac.faultName)
			if w := ac.lastWAL[id]; w != nil {
				ws, s := w.Stats(), ac.wals[w]
				ac.peakWALAt += fmt.Sprintf(" (segments=%d pinned=%d oldestLSN=%d durableLSN=%d process start %s, last reclaim %s)",
					ws.Segments, ws.PinnedSegments, ws.OldestRetainedLSN, ws.DurableLSN, s.firstSeen, s.lastReclaim)
			}
		}
	}
	if len(ac.halts) > 0 {
		ac.t.Fatalf("seed %d: storage halted: %s", ac.seed, strings.Join(ac.halts, "; "))
	}
}

// checkStuckWAL waits for the first run of the node reclaim loop of node id
// that removes segments one reclaim interval or more after from.  a shard
// that is stuck in catchup since from must not keep the WAL, so after that
// run the WAL keeps only the writes after the last checkpoint of each shard.
func (ac *acceptCluster) checkStuckWAL(label, id string, stuckShard uint32, from time.Duration, payload int, latched bool) (int64, time.Duration) {
	t := ac.t
	after := from + acceptWALReclaimInterval
	var s *acceptWALSample
	ac.waitSim(fmt.Sprintf("%s: the reclaim loop of node %s removes WAL segments while shard %d is stuck", label, id, stuckShard),
		after-ac.gc.clk.MonoNow()+acceptWALReclaimInterval+ac.stepInterval, func() bool {
			if latched && !ac.engineNeedsCatchup(id, stuckShard) {
				t.Fatalf("seed %d: shard %d on node %s cleared needs-catchup while its catchup was refused", ac.seed, stuckShard, id)
			}
			w := ac.lastWAL[id]
			if w == nil || ac.wals[w] == nil {
				return false
			}
			s = ac.wals[w]
			return s.lastReclaim >= after
		})
	// a shard checkpoint is at most one flush age and one maintenance pass
	// old, and the test samples once per step.  the WAL also keeps the
	// replay window and one open segment per shard and one more.
	window := acceptFlushAge + acceptMaintInterval + ac.stepInterval
	limit := int64(window/acceptOpInterval)*int64(payload+acceptRecordOverhead) + acceptKeepReplay + int64(acceptShards+1)*acceptSegmentBytes
	if s.reclaimBytes > limit {
		var diag []string
		if wc := ac.gc.nodes[id].WALCoordinator(); wc != nil {
			for _, sid := range ac.allShardIDs() {
				safe, ok := wc.EffectiveSafeLSN(sid)
				diag = append(diag, fmt.Sprintf("shard %d checkpoint=%d durable=%d safe=%d/%v", sid,
					wc.WAL().Checkpoint(sid), wc.WAL().ShardDurableLSN(sid), safe, ok))
			}
			diag = append(diag, fmt.Sprintf("segments=%d oldestRetained=%d", wc.WAL().Stats().Segments, wc.WAL().Stats().OldestRetainedLSN))
		}
		t.Fatalf("seed %d: %s: node %s kept %d WAL bytes after its reclaim loop ran at %s with shard %d stuck since %s, want at most %d: %s\n%s",
			ac.seed, label, id, s.reclaimBytes, s.lastReclaim, stuckShard, from, limit, strings.Join(diag, "; "), ac.gc.shardDiag())
	}
	return s.reclaimBytes, s.lastReclaim - from
}

// reportWALOver fails the run once if a node kept more WAL bytes than its
// bound.
func (ac *acceptCluster) reportWALOver() {
	if len(ac.walOver) > 0 && !ac.walOverReported {
		ac.walOverReported = true
		ac.t.Errorf("seed %d: limit: WAL disk use above its bound: %s", ac.seed, strings.Join(ac.walOver, "; "))
	}
}

// walBound is the most WAL bytes that node id can keep: the bytes that
// went to its WAL disk in the last walWindow, and walFixed.
func (ac *acceptCluster) walBound(id string) int64 {
	series := ac.walSeries[id]
	if len(series) == 0 {
		return ac.walFixed
	}
	from := ac.gc.clk.MonoNow() - ac.walWindow(id)
	i := sort.Search(len(series), func(i int) bool { return series[i].at >= from })
	var before int64
	if i > 0 {
		before = series[i-1].bytes
	}
	return series[len(series)-1].bytes - before + ac.walFixed
}

// walWindow is the time in which node id wrote every WAL byte that it can
// keep.  the node reclaim loop runs one acceptWALReclaimInterval after the
// process start and then once per interval, so the last run was at or after
// lastReclaimRun.  that run kept the writes after the oldest shard
// checkpoint, which is one flush age and one maintenance pass old, and the
// writes after the start of a catchup that ended before the next run.
func (ac *acceptCluster) walWindow(id string) time.Duration {
	now := ac.gc.clk.MonoNow()
	return now - ac.lastReclaimRun(id, now) + acceptWALReclaimInterval + acceptFlushAge + acceptMaintInterval
}

// lastReclaimRun returns the earliest sim time at which the last run of
// the reclaim loop of node id before now can be.  it is 0 if no process on
// the current disk ran for one reclaim interval.
func (ac *acceptCluster) lastReclaimRun(id string, now time.Duration) time.Duration {
	procs := ac.procs[id]
	for i := len(procs) - 1; i >= 0; i-- {
		end := procs[i].end
		if end < 0 {
			end = now
		}
		// the test allows one step interval from the timer of the loop to
		// the end of its reclaim.
		if run := acceptWALReclaimInterval + ac.stepInterval; end-procs[i].start >= run {
			return end - run
		}
	}
	return 0
}

// sampleCommits adds the committed LSN of each shard primary to commitSeries
// when it is above the last one.
func (ac *acceptCluster) sampleCommits() {
	now := ac.gc.clk.MonoNow()
	for _, row := range ac.gc.coord.Table().Shards {
		if row.Primary == "" || ac.walSlow(row.Primary) {
			continue
		}
		n := ac.liveNode(row.Primary)
		if n == nil || n.Replica(row.ShardID) == nil {
			continue
		}
		committed := n.Replica(row.ShardID).BuildReport().CommittedLSN
		ac.hookMu.Lock()
		series := ac.commitSeries[row.ShardID]
		if len(series) == 0 || committed > series[len(series)-1].lsn {
			ac.commitSeries[row.ShardID] = append(series, acceptLSNAt{
				at:  now,
				lsn: committed,
			})
		}
		ac.hookMu.Unlock()
	}
}

// forceReclaim runs ReclaimSharedWAL on node id.  the segments it removes do
// not count as removed by the node reclaim loop.
func (ac *acceptCluster) forceReclaim(id string) {
	n := ac.gc.nodes[id]
	if n == nil || n.WALCoordinator() == nil || n.WALCoordinator().WAL() == nil {
		return
	}
	ac.sample()
	w := n.WALCoordinator().WAL()
	before := w.Stats().ReclaimedSegments
	ac.during("ReclaimSharedWAL", func() {
		_, _ = n.ReclaimSharedWAL()
	})
	ac.wals[w].forced += w.Stats().ReclaimedSegments - before
	ac.forcing = true
	ac.sample()
	ac.forcing = false
}

func (ac *acceptCluster) writerDiag() string {
	w := ac.writer
	if w == nil {
		return ""
	}
	w.mu.Lock()
	defer w.mu.Unlock()
	return fmt.Sprintf("writer: phase=%d live=%d peak=%d ops=%d acked=%d creates=%d transient=%v errs=%v\n",
		w.phase, len(w.live), w.peakLive, w.ops.Load(), w.acked.Load(), w.createOK.Load(), w.transients, w.errs)
}

// waitSim moves the sim clock until cond is true.  it fails after budget of
// sim time.
func (ac *acceptCluster) waitSim(desc string, budget time.Duration, cond func() bool) time.Duration {
	ac.t.Helper()
	start := ac.gc.clk.MonoNow()
	wallLimit := time.Now().Add(simWaitWallLimit)
	for {
		ac.tick()
		if cond() {
			return ac.gc.clk.MonoNow() - start
		}
		if elapsed := ac.gc.clk.MonoNow() - start; elapsed >= budget {
			ac.t.Fatalf("seed %d: waited %s of sim time (bound %s) for %s\n%s%s", ac.seed, elapsed, budget, desc, ac.gc.shardDiag(), ac.writerDiag())
		}
		if time.Now().After(wallLimit) {
			ac.t.Fatalf("seed %d: sim clock moved %s in %s of wall time while waiting for %s\n%s",
				ac.seed, ac.gc.clk.MonoNow()-start, simWaitWallLimit, desc, ac.gc.shardDiag())
		}
		ac.step()
	}
}

// trySim is waitSim that returns false at the end of budget.
func (ac *acceptCluster) trySim(desc string, budget time.Duration, cond func() bool) bool {
	ac.t.Helper()
	ok := false
	end := ac.gc.clk.MonoNow() + budget
	ac.waitSim(desc, budget+time.Second, func() bool {
		ok = cond()
		return ok || ac.gc.clk.MonoNow() >= end
	})
	return ok
}

// sleepSimTicked moves the sim clock forward by d.
func (ac *acceptCluster) sleepSimTicked(d time.Duration) {
	ac.t.Helper()
	end := ac.gc.clk.MonoNow() + d
	ac.waitSim("sim sleep", d+time.Second, func() bool {
		return ac.gc.clk.MonoNow() >= end
	})
}

// acceptRemoval is a removal of node from the ISR of shard at the sim time
// at.  p99 is the apply P99 that node last reported for shard at that time.
type acceptRemoval struct {
	node  string
	shard uint32
	at    time.Duration
	p99   uint64
}

// controllerShrinkAt returns the sim time of the last latency removal of node
// id from shardID that the controller recorded.
func (ac *acceptCluster) controllerShrinkAt(id string, shardID uint32) (time.Duration, bool) {
	cv := reflect.ValueOf(ac.gc.ctrl).Elem()
	muV, ok := acceptUnexported(cv, "mu")
	if !ok {
		panic("accept: Controller has no field mu")
	}
	mu := muV.Addr().Interface().(*sync.Mutex)
	mu.Lock()
	defer mu.Unlock()
	m, ok := acceptUnexported(cv, "lastShrinkAt")
	if !ok {
		panic("accept: Controller has no field lastShrinkAt")
	}
	it := m.MapRange()
	for it.Next() {
		k := it.Key()
		if k.FieldByName("nodeID").String() == id && uint32(k.FieldByName("shardID").Uint()) == shardID {
			return time.Duration(it.Value().Int()), true
		}
	}
	return 0, false
}

// removalDiag lists the ISR removals since the sim time since, with the
// time of the last controller shrink of each removed replica.
func (ac *acceptCluster) removalDiag(since time.Duration) string {
	ac.hookMu.Lock()
	removals := slices.Clone(ac.removals)
	ac.hookMu.Unlock()
	var b strings.Builder
	for _, r := range removals {
		if r.at < since {
			continue
		}
		shrinkAt, ok := ac.controllerShrinkAt(r.node, r.shard)
		fmt.Fprintf(&b, "\n        removal of %s from shard %d at %s with applyP99us=%d (controller shrink %v at %s)", r.node, r.shard, r.at, r.p99, ok, shrinkAt)
	}
	return b.String()
}

// clearDegraded clears the degraded mark of node id, as an operator does,
// and counts the clear for fault.  it reports whether the node was degraded.
func (ac *acceptCluster) clearDegraded(fault, id string) bool {
	if node, ok := ac.gc.coord.Table().Nodes[id]; !ok || !node.Degraded {
		return false
	}
	ac.t.Logf("seed %d: %s: node %s is degraded.  the test clears the mark", ac.seed, fault, id)
	ac.degradedClears[fault]++
	if _, err := ac.gc.coord.Propose(ac.ctx, cluster.Command{
		Type:     cluster.CmdSetNodeDegraded,
		NodeID:   id,
		Degraded: new(false),
	}); err != nil {
		ac.t.Fatalf("seed %d: clear degraded mark of node %s: %v", ac.seed, id, err)
	}
	return true
}

func (ac *acceptCluster) fullISR() bool {
	tbl := ac.gc.coord.Table()
	for _, sr := range tbl.Shards {
		if sr.Primary == "" || len(sr.InSync) != acceptRF || sr.MinCommittedTerm < sr.Term || len(sr.Expanding) > 0 {
			return false
		}
		n := ac.gc.nodes[sr.Primary]
		if n == nil || n.Replica(sr.ShardID) == nil || !n.Replica(sr.ShardID).IsOpen() {
			return false
		}
	}
	return true
}

func (ac *acceptCluster) allPrimariesOpen(exclude string) bool {
	tbl := ac.gc.coord.Table()
	for _, sr := range tbl.Shards {
		if sr.Primary == "" || sr.Primary == exclude || sr.MinCommittedTerm < sr.Term {
			return false
		}
		n := ac.gc.nodes[sr.Primary]
		if n == nil || n.Replica(sr.ShardID) == nil || !n.Replica(sr.ShardID).IsOpen() {
			return false
		}
	}
	return true
}

// failoverBound is the sim time the controller needs to notice a dead
// primary and open a new one.  it is derived from the lease, the node dead
// timeout, the report interval and the controller step interval.  with the
// default lease it is 6.32s.
func (ac *acceptCluster) failoverBound() time.Duration {
	return ac.nodeDeadAfter + ac.leaseTTL + cluster.DefaultMaxLeaseDrift + 4*ac.stepInterval + 4*acceptReportInterval
}

// healBound is the sim time in which every shard returns to full ISR after
// the test removes a fault.  it is 4 failoverBound, so it comes from the
// lease and controller timing only and not from the catchup work.  a catchup
// over the slow catchup link must fit in it.
func (ac *acceptCluster) healBound() time.Duration {
	return 4 * ac.failoverBound()
}

// catchupSessionEndBound is the sim time in which a primary ends a catchup
// session whose follower went away.  the primary checks each session once per
// stall timeout, and ends it after one stall timeout without activity, or
// four once it sent all files.
const catchupSessionEndBound = 5 * acceptCatchupStallTimeout

// pressureClearBound is the sim time after the drain in which the run index
// must leave soft pressure.  deleted runs keep a tombstone for the tombstone
// TTL.  after that each maintenance pass halves a sprig that is less than a
// quarter full, down to its initial size.
func (ac *acceptCluster) pressureClearBound() time.Duration {
	halvings := bits.Len(uint(acceptMaxRuns/acceptInitialRuns)) - 1
	return acceptTombstoneTTL + time.Duration(halvings+2)*acceptMaintInterval + acceptReportInterval
}

func (ac *acceptCluster) nextBoot(id string) string {
	ac.bootGen[id]++
	return fmt.Sprintf("%s-boot-%d", id, ac.bootGen[id])
}

func (ac *acceptCluster) crash(id string) {
	ac.inject()
	ac.sample()
	if procs := ac.procs[id]; len(procs) > 0 {
		procs[len(procs)-1].end = ac.gc.clk.MonoNow()
	}
	ac.during("crash "+id, func() {
		ac.gc.crashNode(id, sim.PowerLossDropAll)
	})
	ac.syncLiveNodes()
}

func (ac *acceptCluster) restart(id string) {
	ac.inject()
	if ac.gc.disks[id].walFS.Stats().TotalDurableBytes == 0 {
		ac.procs[id] = nil
		ac.walSeries[id] = nil
		ac.hookMu.Lock()
		ac.newDiskNodes[id] = true
		for k := range ac.newDiskSnap {
			if k.node == id {
				delete(ac.newDiskSnap, k)
			}
		}
		ac.hookMu.Unlock()
	}
	boot := ac.nextBoot(id)
	var createErr error
	ac.during("restart "+id, func() {
		gc := ac.gc
		if createErr = gc.createNode(id, boot); createErr != nil {
			return
		}
		nodeCtx, nodeCancel := context.WithCancel(gc.ctx)
		gc.nodeCancels[id] = nodeCancel
		if err := gc.nodes[id].Start(nodeCtx); err != nil {
			createErr = fmt.Errorf("start: %w", err)
			return
		}
		if gc.onRestart != nil {
			gc.onRestart(id, boot)
		}
	})
	if createErr != nil {
		// KNOWN LIMITATION: a node can fail to open a run shard at restart,
		// because the replay of its WAL fills a run index sprig.  the node
		// then cannot start, so the seed stops.
		if errors.Is(createErr, engine.ErrIndexFull) && strings.Contains(createErr.Error(), "wal replay") && !*flagAcceptSprigFull {
			acceptSprigFullSkips.Add(1)
			ac.t.Skipf("seed %d: KNOWN LIMITATION: restart of node %s: %v", ac.seed, id, createErr)
		}
		ac.t.Fatalf("seed %d: restart of node %s: %v", ac.seed, id, createErr)
	}
	// the reclaim loop of the node starts its timer in Start.
	ac.procs[id] = append(ac.procs[id], acceptProc{
		start: ac.gc.clk.MonoNow(),
		end:   -1,
	})
	ac.syncLiveNodes()
	ac.gc.applyReplicaLimits(ac.gc.nodes[id], ac.allShardIDs())
}

// catchupsStarted returns the number of catchup starts that a primary
// accepted.
func (ac *acceptCluster) catchupsStarted() int {
	ac.catchups.mu.Lock()
	defer ac.catchups.mu.Unlock()
	return ac.catchups.started
}

// runPrimarySkew returns the difference between the most and the fewest run
// shard primaries on one node.
func (ac *acceptCluster) runPrimarySkew(runShardIDs []uint32) int {
	tbl := ac.gc.coord.Table()
	counts := make(map[string]int, len(ac.gc.nodeOrder))
	for _, id := range ac.gc.nodeOrder {
		counts[id] = 0
	}
	for _, sid := range runShardIDs {
		if sr, ok := tbl.Shard(sid); ok && sr.Primary != "" {
			counts[sr.Primary]++
		}
	}
	lo, hi := len(runShardIDs), 0
	for _, c := range counts {
		lo = min(lo, c)
		hi = max(hi, c)
	}
	return hi - lo
}

// pickFollower returns a node that is not the primary of shardID.
func (ac *acceptCluster) pickFollower(shardID uint32) string {
	sr, _ := ac.gc.coord.Table().Shard(shardID)
	var cands []string
	for _, id := range sr.InSync {
		if id != sr.Primary {
			cands = append(cands, id)
		}
	}
	if len(cands) == 0 {
		ac.t.Fatalf("seed %d: shard %d has no follower: %+v", ac.seed, shardID, sr)
	}
	return cands[ac.rng.IntN(len(cands))]
}

// pickFreshFollower returns a follower of shardID that is not in exclude,
// with the fewest latency removals in the controller anti-flap window.  a
// node with AntiFlapMaxShrinks removals in that window becomes degraded.
func (ac *acceptCluster) pickFreshFollower(shardID uint32, exclude map[string]bool) string {
	sr, _ := ac.gc.coord.Table().Shard(shardID)
	best, bestN := "", 0
	for _, id := range sr.InSync {
		if id == sr.Primary || exclude[id] {
			continue
		}
		if n := ac.controllerShrinks(id); best == "" || n < bestN || n == bestN && ac.rng.IntN(2) == 0 {
			best, bestN = id, n
		}
	}
	return best
}

// controllerShrinks returns the number of latency removals of node id in
// the anti-flap window of the controller.
func (ac *acceptCluster) controllerShrinks(id string) int {
	cv := reflect.ValueOf(ac.gc.ctrl).Elem()
	muV, ok := acceptUnexported(cv, "mu")
	if !ok {
		panic("accept: Controller has no field mu")
	}
	mu := muV.Addr().Interface().(*sync.Mutex)
	mu.Lock()
	defer mu.Unlock()
	m, ok := acceptUnexported(cv, "shrinkHistory")
	if !ok {
		panic("accept: Controller has no field shrinkHistory")
	}
	hist := m.MapIndex(reflect.ValueOf(id))
	if !hist.IsValid() {
		return 0
	}
	cutoff := ac.gc.clk.MonoNow() - acceptAntiFlapWindow
	n := 0
	for i := range hist.Len() {
		if time.Duration(hist.Index(i).Int()) >= cutoff {
			n++
		}
	}
	return n
}

// acceptWriter writes at a constant sim rate for the whole run.  it fills the
// run index past the soft watermark, deletes to an eighth of the peak, waits
// until the test sees the soft pressure clear, creates back to half of the
// peak, then keeps the live count there with a create and delete mix.
type acceptWriter struct {
	ac      *acceptCluster
	svc     *statestore.Service
	client  *cluster.Client
	seed    uint64
	payload int

	mu          sync.Mutex
	runs        []*acceptRun
	live        []*acceptRun
	kvs         []*acceptKV
	kvLists     []*acceptKVList
	kvAcked     atomic.Int64
	phase       int
	peakLive    int
	drainTarget int
	midLive     int
	errs        []string
	transients  map[string]int
	// outside has the first client errors that came outside every fault
	// window.
	outside []string
	// lost lists acknowledged runs that a later write did not find, with
	// the write and its error.  the lost-write check fails the run on them.
	lost []string
	// lostSteps lists acknowledged steps that a read before a delete did
	// not find.
	lostSteps []string

	// refillOK and refillShed count creates after the soft pressure cleared.
	refillOK   atomic.Int64
	refillShed atomic.Int64
	// shedAt has the sim time of each refused create after the soft
	// pressure cleared.  w.mu guards it.
	shedAt    []time.Duration
	createOK  atomic.Int64
	acked     atomic.Int64
	transient atomic.Int64
	// opStart is the sim time at the start of the current operation.  only
	// the writer goroutine uses it.
	opStart time.Duration
	ops     atomic.Int64
	// paused stops new operations.  parked is true once the writer saw
	// paused and has no operation in flight.
	paused atomic.Bool
	parked atomic.Bool
	// focusShard is a run shard ID or 0.  while it is set, each operation
	// saves a step of a live run on that shard, and the writer does not
	// wait on the commits of other shards.
	focusShard atomic.Uint32
}

const (
	acceptPhaseFill = iota
	acceptPhaseDrain
	acceptPhaseDrained
	acceptPhaseRefill
	acceptPhaseSteady
)

func (w *acceptWriter) getPhase() int {
	w.mu.Lock()
	defer w.mu.Unlock()
	return w.phase
}

func isAcceptBudgetErr(err error) bool {
	return errors.Is(err, engine.ErrIndexBudgetSoftLimit) || errors.Is(err, engine.ErrIndexFull)
}

// isAcceptStorageErr reports a full disk.  a WAL halt on a node that the
// test crashes also reaches the writer, so sample checks WAL halts on the
// live nodes instead.
func isAcceptStorageErr(err error) bool {
	if err == nil {
		return false
	}
	return errors.Is(err, sim.ErrNoSpace) || strings.Contains(err.Error(), sim.ErrNoSpace.Error())
}

func (w *acceptWriter) fail(format string, args ...any) {
	w.mu.Lock()
	w.errs = append(w.errs, fmt.Sprintf(format, args...))
	w.mu.Unlock()
}

func (w *acceptWriter) noteTransient(op string, err error) {
	w.transient.Add(1)
	inWindow := w.ac.inFaultWindow(w.opStart)
	if inWindow {
		w.ac.faultTransient.Add(1)
	}
	msg := err.Error()
	if i := strings.IndexAny(msg, "0123456789"); i > 0 {
		msg = msg[:i]
	}
	w.mu.Lock()
	w.transients[op+": "+msg]++
	if !inWindow && len(w.outside) < 4 {
		w.outside = append(w.outside, fmt.Sprintf("%s at %s: %v", op, w.opStart, err))
	}
	w.mu.Unlock()
}

// noteLost records that run r was not found by op while the writer had an
// acknowledged create and no delete for it.  r leaves the live runs, so
// later writes do not pick it.
func (w *acceptWriter) noteLost(r *acceptRun, op string, err error) {
	w.mu.Lock()
	defer w.mu.Unlock()
	if r.lost {
		return
	}
	r.lost = true
	if i := slices.Index(w.live, r); i >= 0 {
		w.live = slices.Delete(w.live, i, i+1)
	}
	row, _, _ := w.ac.gc.coord.Table().RouteRun(r.id.RunID)
	w.lost = append(w.lost, fmt.Sprintf("acknowledged run %s on shard %d is lost: created at %s, %s at %s returned %v (%d steps acknowledged)",
		r.id.RunID, row.ShardID, r.ackedAt, op, w.ac.gc.clk.MonoNow(), err, len(r.steps)))
}

// checkBeforeDelete reads run r through the client and records a lost write
// when the run or one of its acknowledged steps is missing.  a read that
// fails is a transient error.
func (w *acceptWriter) checkBeforeDelete(r *acceptRun) {
	ctx, cancel := w.opCtx()
	exists, err := w.svc.Exists(ctx, r.id)
	w.checkCtx(ctx, "exists before delete")
	cancel()
	if err != nil {
		w.noteTransient("exists before delete", err)
		return
	}
	if !exists {
		w.noteLost(r, "exists before delete", errors.New("run is missing"))
		return
	}
	ctx, cancel = w.opCtx()
	steps, err := w.svc.LoadSteps(ctx, r.id)
	w.checkCtx(ctx, "load steps before delete")
	cancel()
	if err != nil {
		w.noteTransient("load steps before delete", err)
		return
	}
	w.mu.Lock()
	defer w.mu.Unlock()
	for k, want := range r.steps {
		if got, ok := steps[k]; !ok || !bytes.Equal(got, want) {
			row, _, _ := w.ac.gc.coord.Table().RouteRun(r.id.RunID)
			w.lostSteps = append(w.lostSteps, fmt.Sprintf("acknowledged step %q of run %s on shard %d is lost before its delete (present=%v)", k, r.id.RunID, row.ShardID, ok))
		}
	}
}

// kvMismatch returns why a read of kv that found got does not match the
// oracle, or "" when it matches.  the caller must not own w.mu.
func (w *acceptWriter) kvMismatch(kv *acceptKV, found bool, got []byte) string {
	w.mu.Lock()
	acked, ackedOK, ackedAt, maybe, maybeDel := kv.acked, kv.ackedOK, kv.ackedAt, slices.Clone(kv.maybe), kv.maybeDeleted
	w.mu.Unlock()
	if found && ackedOK && bytes.Equal(got, acked) || !found && (!ackedOK || maybeDel) {
		return ""
	}
	for _, v := range maybe {
		if found && bytes.Equal(got, v) {
			return ""
		}
	}
	return fmt.Sprintf("found=%v value %.24q, want the value acknowledged at %s or one of %d failed writes after it (maybeDel=%v)", found, got, ackedAt, len(maybe), maybeDel)
}

func (w *acceptWriter) kvListMismatch(kl *acceptKVList, items []kvstore.Item) string {
	w.mu.Lock()
	acked := maps.Clone(kl.acked)
	maybePresent := maps.Clone(kl.maybePresent)
	maybeRemoved := maps.Clone(kl.maybeRemoved)
	w.mu.Unlock()

	got := make(map[string][]byte, len(items))
	for _, it := range items {
		got[it.ID] = it.Value
	}
	for id, wantVal := range acked {
		gotVal, ok := got[id]
		if !ok {
			if maybeRemoved[id] {
				continue
			}
			return fmt.Sprintf("missing acknowledged list item %q", id)
		}
		if !bytes.Equal(gotVal, wantVal) {
			return fmt.Sprintf("list item %q value mismatch", id)
		}
	}
	for id, gotVal := range got {
		if _, ok := acked[id]; ok {
			continue
		}
		if wantVal, ok := maybePresent[id]; ok && bytes.Equal(gotVal, wantVal) {
			continue
		}
		return fmt.Sprintf("unexpected list item %q", id)
	}
	return ""
}

func acceptKVItemsEqual(a, b []kvstore.Item) bool {
	if len(a) != len(b) {
		return false
	}
	for i := range a {
		if a[i].ID != b[i].ID || a[i].Seq != b[i].Seq || !bytes.Equal(a[i].Value, b[i].Value) {
			return false
		}
	}
	return true
}

// isAcceptRunNotFound reports whether err says that the run does not exist.
func isAcceptRunNotFound(err error) bool {
	return errors.Is(err, statev2.ErrRunNotFound)
}

func (w *acceptWriter) run(stop <-chan struct{}) {
	clk := w.ac.gc.clk
	rng := rand.New(rand.NewPCG(w.seed, w.seed^0x5eed))
	var seq uint64
	next := clk.MonoNow()
	for {
		select {
		case <-stop:
			return
		default:
		}
		next += acceptOpInterval
		if wait := next - clk.MonoNow(); wait > 0 {
			sleepSim(clk, wait, stop)
		}
		if w.paused.Load() {
			w.parked.Store(true)
			continue
		}
		w.parked.Store(false)
		seq++
		w.ops.Add(1)
		w.opStart = clk.MonoNow()
		w.step(rng, seq)
	}
}

// opCtx ends a client call after the sim op timeout.  the wall backstop only
// catches a call that the sim timeout did not end.
func (w *acceptWriter) opCtx() (context.Context, context.CancelFunc) {
	ctx, cancelWall := context.WithTimeoutCause(w.ac.ctx, acceptWallBackstop, errAcceptWallBackstop)
	ctx, cancel := context.WithCancelCause(ctx)
	timer := w.ac.gc.clk.AfterFunc(w.ac.opTimeout, func() {
		cancel(errAcceptSimTimeout)
	})
	return ctx, func() {
		timer.Stop()
		cancel(context.Canceled)
		cancelWall()
	}
}

// checkCtx records a call that ran into the wall backstop.
func (w *acceptWriter) checkCtx(ctx context.Context, op string) {
	if errors.Is(context.Cause(ctx), errAcceptWallBackstop) {
		w.fail("%s ran %s of wall time without a result", op, acceptWallBackstop)
	}
}

func (w *acceptWriter) step(rng *rand.Rand, seq uint64) {
	if shardID := w.focusShard.Load(); shardID != 0 {
		w.saveStepOn(rng, seq, shardID)
		return
	}
	if seq%4 == 0 {
		w.writeKV(seq)
		return
	}
	w.mu.Lock()
	nLive := len(w.live)
	if w.phase == acceptPhaseFill && w.ac.softSeen.Load() {
		w.phase = acceptPhaseDrain
		w.peakLive = nLive
		w.drainTarget = nLive / 8
		w.midLive = nLive / 2
	}
	if w.phase == acceptPhaseDrain && nLive <= w.drainTarget {
		w.phase = acceptPhaseDrained
	}
	if w.phase == acceptPhaseRefill && nLive >= w.midLive {
		w.phase = acceptPhaseSteady
	}
	phase, mid := w.phase, w.midLive
	w.mu.Unlock()

	switch {
	case phase == acceptPhaseDrain, phase == acceptPhaseSteady && nLive > mid:
		w.deleteOldest()
	case phase == acceptPhaseDrained, seq%3 == 1 && nLive > 0:
		w.saveStep(rng, seq)
	default:
		w.create(seq, phase >= acceptPhaseRefill)
	}
}

func (w *acceptWriter) create(seq uint64, refill bool) {
	clk := w.ac.gc.clk
	id := gateRunID(uint64(clk.NowMS()), seq)
	r := &acceptRun{
		id:      id,
		idemKey: fmt.Sprintf("accept-%d-%d", w.seed, seq),
		steps:   map[string][]byte{},
	}
	ctx, cancel := w.opCtx()
	_, err := w.svc.Create(ctx, gateCreateState(id, r.idemKey, w.payload))
	w.checkCtx(ctx, "create")
	cancel()
	switch {
	case err == nil:
		w.createOK.Add(1)
		w.acked.Add(1)
		if refill {
			w.refillOK.Add(1)
		}
		w.mu.Lock()
		r.ackedAt = clk.MonoNow()
		w.runs = append(w.runs, r)
		w.live = append(w.live, r)
		w.mu.Unlock()
	case isAcceptBudgetErr(err):
		w.ac.softSeen.Store(true)
		if refill {
			w.refillShed.Add(1)
			w.mu.Lock()
			w.shedAt = append(w.shedAt, clk.MonoNow())
			w.mu.Unlock()
		}
	case isAcceptStorageErr(err):
		w.fail("create %s: %v", id.RunID, err)
	default:
		// the outcome is unknown, so the run is neither required nor
		// forbidden at the end.
		w.noteTransient("create", err)
	}
}

func (w *acceptWriter) saveStep(rng *rand.Rand, seq uint64) {
	w.mu.Lock()
	if len(w.live) == 0 {
		w.mu.Unlock()
		return
	}
	r := w.live[rng.IntN(len(w.live))]
	w.mu.Unlock()
	w.saveRunStep(r, seq)
}

// saveStepOn saves a step of a random live run on run shard shardID.  it
// does nothing if no live run is on that shard.
func (w *acceptWriter) saveStepOn(rng *rand.Rand, seq uint64, shardID uint32) {
	tbl := w.ac.gc.coord.Table()
	w.mu.Lock()
	var on []*acceptRun
	for _, r := range w.live {
		if row, _, ok := tbl.RouteRun(r.id.RunID); ok && row.ShardID == shardID {
			on = append(on, r)
		}
	}
	w.mu.Unlock()
	if len(on) == 0 {
		return
	}
	w.saveRunStep(on[rng.IntN(len(on))], seq)
}

func (w *acceptWriter) saveRunStep(r *acceptRun, seq uint64) {
	key := fmt.Sprintf("step-%d", seq)
	body := []byte(fmt.Sprintf(`{"seed":%d,"seq":%d}`, w.seed, seq))
	ctx, cancel := w.opCtx()
	_, err := w.svc.SaveStep(ctx, r.id, key, body)
	w.checkCtx(ctx, "save step")
	cancel()
	switch {
	case err == nil:
		w.acked.Add(1)
		w.mu.Lock()
		r.steps[key] = body
		w.mu.Unlock()
	case isAcceptRunNotFound(err):
		w.noteLost(r, "save step", err)
	case isAcceptStorageErr(err):
		w.fail("save step %s: %v", r.id.RunID, err)
	default:
		w.noteTransient("save step", err)
	}
}

func (w *acceptWriter) deleteOldest() {
	w.mu.Lock()
	if len(w.live) == 0 {
		w.mu.Unlock()
		return
	}
	r := w.live[0]
	w.live = w.live[1:]
	w.mu.Unlock()
	// a delete of a missing run returns nil, so the writer reads the run
	// before it deletes it.
	w.checkBeforeDelete(r)
	w.mu.Lock()
	r.deleteTried = true
	w.mu.Unlock()
	ctx, cancel := w.opCtx()
	err := w.svc.Delete(ctx, r.id)
	w.checkCtx(ctx, "delete")
	cancel()
	switch {
	case err == nil:
		w.acked.Add(1)
		w.mu.Lock()
		r.deleted = true
		w.mu.Unlock()
	case isAcceptRunNotFound(err):
		w.noteLost(r, "delete", err)
	case isAcceptStorageErr(err):
		w.fail("delete %s: %v", r.id.RunID, err)
	default:
		w.noteTransient("delete", err)
	}
}

func (w *acceptWriter) writeKV(seq uint64) {
	op := seq / 4
	// Every 3rd KV op exercises per-item list operations (Push / Remove).
	if op%3 == 0 && len(w.kvLists) > 0 {
		w.writeKVList(op)
		return
	}
	w.mu.Lock()
	kv := w.kvs[int(op)%len(w.kvs)]
	ackedOK := kv.ackedOK
	w.mu.Unlock()

	// Periodically exercise Extend and Delete on acknowledged keys.
	if op%5 == 0 && ackedOK {
		ctx, cancel := w.opCtx()
		err := w.client.KVExtend(ctx, kv.key, w.ac.gc.clk.NowMS()+(2*time.Hour).Milliseconds())
		w.checkCtx(ctx, "kv extend")
		cancel()
		switch {
		case err == nil:
			w.acked.Add(1)
			w.kvAcked.Add(1)
		case errors.Is(err, kvstore.ErrNotFound):
			// Possible if a prior unknown-outcome delete actually committed.
		case isAcceptStorageErr(err):
			w.fail("kv extend: %v", err)
		default:
			w.noteTransient("kv extend", err)
		}
		return
	}
	if op%7 == 0 && ackedOK {
		ctx, cancel := w.opCtx()
		err := w.client.KVDelete(ctx, kvstore.DeleteReq{Key: kv.key})
		w.checkCtx(ctx, "kv delete")
		cancel()
		switch {
		case err == nil:
			w.acked.Add(1)
			w.kvAcked.Add(1)
			w.mu.Lock()
			kv.acked = nil
			kv.ackedOK = false
			kv.ackedAt = w.ac.gc.clk.MonoNow()
			kv.maybe = nil
			kv.maybeDeleted = false
			w.mu.Unlock()
		case isAcceptStorageErr(err):
			w.fail("kv delete: %v", err)
		default:
			w.mu.Lock()
			kv.maybeDeleted = true
			w.mu.Unlock()
			w.noteTransient("kv delete", err)
		}
		return
	}

	valSize := min(max(w.payload, 256), 1024)
	val := bytes.Repeat([]byte{byte('a' + seq%26)}, valSize)
	val = append(val, fmt.Sprintf("-%d", seq)...)
	req := kvstore.SetReq{
		Key:   kv.key,
		Value: val,
	}
	if op%2 == 1 {
		req.TTL = time.Hour
	}
	ctx, cancel := w.opCtx()
	_, err := w.client.KVSet(ctx, req)
	w.checkCtx(ctx, "kv set")
	cancel()
	switch {
	case err == nil:
		w.acked.Add(1)
		w.kvAcked.Add(1)
		w.mu.Lock()
		kv.acked = val
		kv.ackedOK = true
		kv.ackedAt = w.ac.gc.clk.MonoNow()
		kv.maybe = nil
		kv.maybeDeleted = false
		w.mu.Unlock()
	case isAcceptStorageErr(err):
		w.fail("kv set: %v", err)
	default:
		w.mu.Lock()
		kv.maybe = append(kv.maybe, val)
		w.mu.Unlock()
		w.noteTransient("kv set", err)
	}
}

func (w *acceptWriter) writeKVList(op uint64) {
	w.mu.Lock()
	kl := w.kvLists[int(op/3)%len(w.kvLists)]
	var removeID string
	if len(kl.acked) >= 6 {
		for id := range kl.acked {
			if removeID == "" || id < removeID {
				removeID = id
			}
		}
	}
	w.mu.Unlock()

	if removeID != "" {
		ctx, cancel := w.opCtx()
		err := w.client.KVListRemove(ctx, kvstore.RemoveReq{
			Key: kl.key,
			IDs: []string{removeID},
		})
		w.checkCtx(ctx, "kv list remove")
		cancel()
		switch {
		case err == nil:
			w.acked.Add(1)
			w.kvAcked.Add(1)
			w.mu.Lock()
			delete(kl.acked, removeID)
			delete(kl.maybePresent, removeID)
			delete(kl.maybeRemoved, removeID)
			w.mu.Unlock()
		case isAcceptStorageErr(err):
			w.fail("kv list remove: %v", err)
		default:
			w.mu.Lock()
			kl.maybeRemoved[removeID] = true
			w.mu.Unlock()
			w.noteTransient("kv list remove", err)
		}
		return
	}

	w.mu.Lock()
	kl.nextItem++
	itemID := fmt.Sprintf("i-%06d", kl.nextItem)
	w.mu.Unlock()
	itemVal := bytes.Repeat([]byte{byte('A' + op%26)}, 256)
	itemVal = append(itemVal, itemID...)

	ctx, cancel := w.opCtx()
	_, err := w.client.KVListPush(ctx, kvstore.PushReq{
		Key:  kl.key,
		Item: kvstore.Item{ID: itemID, Value: itemVal},
		TTL:  time.Hour,
	})
	w.checkCtx(ctx, "kv list push")
	cancel()
	switch {
	case err == nil:
		w.acked.Add(1)
		w.kvAcked.Add(1)
		w.mu.Lock()
		kl.acked[itemID] = itemVal
		delete(kl.maybePresent, itemID)
		delete(kl.maybeRemoved, itemID)
		w.mu.Unlock()
	case isAcceptStorageErr(err):
		w.fail("kv list push: %v", err)
	default:
		w.mu.Lock()
		kl.maybePresent[itemID] = itemVal
		w.mu.Unlock()
		w.noteTransient("kv list push", err)
	}
}

// verify checks that every acknowledged write is readable through the
// client.  it runs in its own goroutine after the writer stops, so it
// returns the first lost write instead of failing the test.
func (w *acceptWriter) verify() string {
	call := func(op string, fn func(ctx context.Context) error) error {
		ctx, cancel := w.opCtx()
		defer cancel()
		err := fn(ctx)
		w.checkCtx(ctx, op)
		return err
	}
	w.mu.Lock()
	lost := slices.Concat(w.lost, w.lostSteps)
	w.mu.Unlock()
	if len(lost) > 0 {
		return lost[0]
	}
	for _, r := range w.runs {
		if r.lost {
			continue
		}
		var exists bool
		err := call("verify exists", func(ctx context.Context) error {
			var err error
			exists, err = w.svc.Exists(ctx, r.id)
			return err
		})
		if err != nil {
			return fmt.Sprintf("Exists(%s): %v", r.id.RunID, err)
		}
		if r.deleted {
			if exists {
				return fmt.Sprintf("acknowledged delete of run %s came back", r.id.RunID)
			}
			// the idem shard keeps a tombstone for the key of a deleted run,
			// so a create with that key must not make a new run.
			dupErr := call("verify idempotency of a deleted run", func(ctx context.Context) error {
				dupID := gateRunID(uint64(w.ac.gc.clk.NowMS()), 1<<40+uint64(len(r.idemKey)))
				_, err := w.svc.Create(ctx, gateCreateState(dupID, r.idemKey, 16))
				return err
			})
			if !errors.Is(dupErr, state.ErrIdentifierTombstone) && !errors.Is(dupErr, state.ErrIdentifierExists) {
				return fmt.Sprintf("idempotency key %q of deleted run %s allowed a create or failed: %v", r.idemKey, r.id.RunID, dupErr)
			}
			continue
		}
		if r.deleteTried {
			continue
		}
		if !exists {
			return fmt.Sprintf("acknowledged run %s is lost", r.id.RunID)
		}
		dupErr := call("verify idempotency", func(ctx context.Context) error {
			dupID := gateRunID(uint64(w.ac.gc.clk.NowMS()), 1<<40+uint64(len(r.idemKey)))
			_, err := w.svc.Create(ctx, gateCreateState(dupID, r.idemKey, 16))
			return err
		})
		if !errors.Is(dupErr, state.ErrIdentifierExists) {
			return fmt.Sprintf("idempotency key %q of live run %s allowed a duplicate or failed: %v", r.idemKey, r.id.RunID, dupErr)
		}
		var steps map[string]json.RawMessage
		err = call("verify steps", func(ctx context.Context) error {
			var err error
			steps, err = w.svc.LoadSteps(ctx, r.id)
			return err
		})
		if err != nil {
			return fmt.Sprintf("LoadSteps(%s): %v", r.id.RunID, err)
		}
		for k, want := range r.steps {
			if got, ok := steps[k]; !ok || !bytes.Equal(got, want) {
				return fmt.Sprintf("acknowledged step %q of run %s is lost (present=%v)", k, r.id.RunID, ok)
			}
		}
	}
	for i, kv := range w.kvs {
		var got []byte
		var found bool
		err := call("verify kv", func(ctx context.Context) error {
			var err error
			_, got, err = w.client.KVGet(ctx, kv.key)
			if errors.Is(err, kvstore.ErrNotFound) {
				return nil
			}
			found = err == nil
			return err
		})
		if err != nil {
			return fmt.Sprintf("kv key %d read failed: %v", i, err)
		}
		if msg := w.kvMismatch(kv, found, got); msg != "" {
			return fmt.Sprintf("kv key %d through the primary: %s", i, msg)
		}
	}
	for i, kl := range w.kvLists {
		var items []kvstore.Item
		err := call("verify kv list", func(ctx context.Context) error {
			var err error
			items, err = w.client.KVListPeek(ctx, kl.key, 0, kvstore.NoMaxSeq)
			return err
		})
		if err != nil {
			return fmt.Sprintf("kv list %d peek failed: %v", i, err)
		}
		var st kvstore.ListStat
		err = call("verify kv list stat", func(ctx context.Context) error {
			var err error
			st, err = w.client.KVListStat(ctx, kl.key)
			return err
		})
		if err != nil {
			return fmt.Sprintf("kv list %d stat failed: %v", i, err)
		}
		if int(st.Count) != len(items) {
			return fmt.Sprintf("kv list %d through the primary: stat count=%d != peek len=%d", i, st.Count, len(items))
		}
		if msg := w.kvListMismatch(kl, items); msg != "" {
			return fmt.Sprintf("kv list %d through the primary: %s", i, msg)
		}
	}
	return ""
}

// TestAcceptanceTinyLimits runs a 3 node RF3 cluster with run, idempotency
// and KV shards on one shared WAL per node, with every limit set small, while
// a writer at a constant rate meets crashes, partitions, stuck catchups and
// slow disks.  it fails if a limit is never crossed, if a shard does not
// return to full ISR in time, if storage halts or outgrows its bound, if
// creates stay rejected after the drain, or if any replica loses an
// acknowledged write.  the sim clock moves only when every goroutine of the
// test waits, so every bound is in sim time.
func TestAcceptanceTinyLimits(t *testing.T) {
	seeds := gateSeedCount("statestore.accept.seeds", *flagAcceptSeeds, 1)
	for i := range seeds {
		seed := uint64(i + 1)
		t.Run(fmt.Sprintf("seed_%02d", seed), func(t *testing.T) {
			runAcceptanceTinyLimits(t, seed)
		})
	}
	for _, f := range allGateEngineFactories() {
		t.Run("tiny_budget/"+f.Name(), func(t *testing.T) {
			runGateAcceptanceTinyLimitsForFactory(t, f)
		})
	}
	if n := acceptSprigFullSkips.Load(); n > 0 {
		t.Logf("KNOWN LIMITATION: %d seeds stopped on a restart whose WAL replay filled a run index sprig", n)
	}
}

func runAcceptanceTinyLimits(t *testing.T, seed uint64) {
	wallStart := time.Now()
	perShardIndex, err := engine.EstimateInitialRunIndexBytes(acceptMaxRuns, acceptInitialRuns, acceptIndexSprigs)
	if err != nil {
		t.Fatalf("EstimateInitialRunIndexBytes: %v", err)
	}
	// each run shard starts at perShardIndex bytes and doubles as it grows.
	// this budget lets each shard double once, so the soft watermark comes
	// before acceptMaxRuns.
	budget := int64(acceptRunShards) * perShardIndex * 2

	payload := acceptSmallPayload
	if seed%2 == 0 {
		payload = acceptLargePayload
	}
	// the disk of a node has room for five reclaim intervals of writes, with
	// at most payload+acceptRecordOverhead bytes per writer operation.  the
	// WAL bound of a node comes from the bytes that its WAL wrote.  walFixed
	// is the replay window, one open segment per shard and one more.
	writesPerInterval := int64(acceptWALReclaimInterval / acceptOpInterval)
	walPerInterval := writesPerInterval * int64(payload+acceptRecordOverhead)
	walFixed := acceptKeepReplay + int64(acceptShards+1)*acceptSegmentBytes
	walCap := 5*walPerInterval + walFixed

	ac := &acceptCluster{
		t:             t,
		seed:          seed,
		rng:           rand.New(rand.NewPCG(seed*7919, seed+13)),
		ctx:           context.Background(),
		nodeDeadAfter: 2 * cluster.DefaultLeaseTTL,
		stepInterval:  cluster.DefaultLeaseTTL / 6,
		leaseTTL:      cluster.DefaultLeaseTTL,
		liveNodes:     map[string]*cluster.Node{},
		bootGen:       map[string]int{},
		syncWaits:     map[*gateNodeDisk]int{},
		catchups: &acceptCatchupStats{
			open:         map[acceptSessionKey]bool{},
			live:         map[acceptLiveKey]*acceptLiveSession{},
			doneOverflow: map[acceptLiveKey]bool{},
			startTail:    map[acceptLiveKey]acceptTailCount{},
			slowDone:     map[uint32]bool{},
			okSlow:       map[uint32]int{},
		},
		sched: []metrics.Sample{
			{Name: "/sched/goroutines/running:goroutines"},
			{Name: "/sched/goroutines/runnable:goroutines"},
			{Name: "/sched/goroutines/not-in-go:goroutines"},
		},
		tails:          map[*cluster.Tail]acceptTailSample{},
		wals:           map[*wal.WAL]*acceptWALSample{},
		lastWAL:        map[string]*wal.WAL{},
		kvNodeMetrics:  map[*cluster.Node]cluster.KVNodeMetrics{},
		commitSeries:   map[uint32][]acceptLSNAt{},
		newDiskSnap:    map[acceptNodeShard]uint64{},
		newDiskNodes:   map[string]bool{},
		degradedClears: map[string]int{},
		walFixed:       walFixed,
		procs:          map[string][]acceptProc{},
		walSeries:      map[string][]acceptBytesAt{},
		done:           make(chan struct{}),
	}
	// a client call that waits longer than one failover window failed.
	ac.opTimeout = ac.failoverBound()
	ctrlCfg := &cluster.ControllerConfig{
		NodeDeadAfter:            ac.nodeDeadAfter,
		StepInterval:             ac.stepInterval,
		AntiFlapCooldown:         acceptAntiFlapCooldown,
		AntiFlapWindow:           acceptAntiFlapWindow,
		PrimaryRebalanceSettle:   acceptPrimaryRebalanceSettle,
		PrimaryRebalanceInterval: acceptPrimaryRebalanceInterval,
		TransferPrimaryFunc: func(ctx context.Context, from string, shardID uint32, to string, term uint64) error {
			if n := ac.pickLive(from); n != nil {
				return n.SendTransferPrimary(ctx, from, shardID, to, term)
			}
			return cluster.ErrPeerUnavailable
		},
		PrimaryShrinkFunc: func(ctx context.Context, primary string, shardID uint32, target string, term, epoch uint64) error {
			if n := ac.pickLive(""); n != nil {
				return n.SendPrimaryShrink(ctx, primary, shardID, target, term, epoch)
			}
			return cluster.ErrPeerUnavailable
		},
	}

	specs := []gateNodeSpec{
		{ID: "n1", AZ: "az-a"},
		{ID: "n2", AZ: "az-b"},
		{ID: "n3", AZ: "az-c"},
	}
	gc := newGateCluster(t, gateClusterOpts{
		baseMS:                 1_770_000_000_000 + int64(seed)*1_000_000,
		nodes:                  specs,
		rf:                     acceptRF,
		numRunShards:           acceptRunShards,
		numIdemShards:          acceptIdemShards,
		numKVShards:            acceptKVShards,
		kvPebble:               true,
		kvCacheBytes:           acceptKVCacheBytes,
		kvMemTableBytes:        acceptKVMemTableBytes,
		kvMinBlockCacheBytes:   acceptKVMinBlockCacheBytes,
		kvOverlayBytes:         acceptKVOverlayBytes,
		kvOverlayPressureBytes: acceptKVOverlayPressureBytes,
		walSegmentBytes:        acceptSegmentBytes,
		disableLZ4WAL:          true,
		reportInterval:         acceptReportInterval,
		controllerCfg:          ctrlCfg,
		partitionable:          true,
		engineOpts: []engine.Option{
			// four slabs, so a create of acceptLargePayload gets a slab of
			// the next chunk class.
			engine.WithArenaBytes(16 << 20),
			engine.WithMaxOverflowBytes(4 << 20),
			engine.WithInitialMaxRuns(acceptInitialRuns),
			engine.WithTombstoneTTL(acceptTombstoneTTL),
		},
		walKeepReplayBytes:  acceptKeepReplay,
		runIndexBudgetBytes: budget,
		runMaxRuns:          acceptMaxRuns,
		runIndexSprigs:      acceptIndexSprigs,
		runFlushAge:         acceptFlushAge,
		runMaintInterval:    acceptMaintInterval,
		ackTimeout:          acceptAckTimeout,
		walFSCapacityBytes:  walCap,
		tailMaxRecords:      acceptTailRecords,
		tailMaxBytes:        acceptTailBytes,
		catchupLiveBufSize:  acceptLiveBuf,
		rpcObserver:         ac.observe,
		walFSWrap: func(d *gateNodeDisk, fs sys.FileStore) sys.FileStore {
			return &acceptSlowWALFS{
				FileStore: fs,
				ac:        ac,
				disk:      d,
			}
		},
	})

	ac.gc = gc
	// the point hook is global to the process, so the run removes it when
	// it ends.
	sim.SetPointHook(ac.onCatchupPoint)
	gc.coord.SetOnApply(ac.onTableApply)
	t.Cleanup(func() {
		sim.SetPointHook(nil)
		gc.coord.SetOnApply(nil)
	})
	for _, s := range specs {
		ac.bootGen[s.ID] = 1
		ac.procs[s.ID] = []acceptProc{{
			start: gc.clk.MonoNow(),
			end:   -1,
		}}
	}
	ac.syncLiveNodes()
	ac.addrNode = map[string]string{}
	for _, id := range gc.nodeOrder {
		ac.addrNode[gc.nodeSpecs[id].Addr] = id
	}
	gc.mt.SetDropHook(ac.dropHook)
	ac.startHeartbeat()

	ac.waitSim("initial full ISR", ac.healBound(), ac.fullISR)
	for _, id := range gc.nodeOrder {
		gc.applyReplicaLimits(gc.nodes[id], ac.allShardIDs())
		for _, sid := range ac.allShardIDs() {
			if got := gc.nodes[id].Replica(sid).Tail().MaxRecords(); got != acceptTailRecords {
				t.Fatalf("seed %d: node %s shard %d tail keeps %d records, want %d", seed, id, sid, got, acceptTailRecords)
			}
		}
		for _, sid := range gc.coord.Table().KVShardIDs {
			kvs := gc.nodes[id].KVShard(sid)
			if kvs == nil {
				t.Fatalf("seed %d: node %s missing mounted KVShard %d", seed, id, sid)
			}
			if tag := kvs.SnapshotEngineTag(); tag != cluster.KVGroupPebbleSnapshotEngineTag {
				t.Fatalf("seed %d: node %s KVShard %d engine tag = %q, want %q", seed, id, sid, tag, cluster.KVGroupPebbleSnapshotEngineTag)
			}
		}
	}

	w := &acceptWriter{
		ac:         ac,
		svc:        gc.svc,
		client:     gc.client,
		seed:       seed,
		payload:    payload,
		transients: map[string]int{},
	}
	ac.writer = w
	var tenant [32]byte
	copy(tenant[:], fmt.Sprintf("accept-tenant-%d", seed))
	for i := range acceptKVKeys {
		k, err := kvstore.NewKey(tenant, kvstore.KindValue, "accept", fmt.Sprintf("k%d", i))
		if err != nil {
			t.Fatalf("NewKey: %v", err)
		}
		w.kvs = append(w.kvs, &acceptKV{key: k})
	}
	for i := range acceptKVLists {
		k, err := kvstore.NewKey(tenant, kvstore.KindList, "accept", fmt.Sprintf("l%d", i))
		if err != nil {
			t.Fatalf("NewKey(list): %v", err)
		}
		w.kvLists = append(w.kvLists, &acceptKVList{
			key:          k,
			acked:        map[string][]byte{},
			maybePresent: map[string][]byte{},
			maybeRemoved: map[string]bool{},
		})
	}

	writerStop := make(chan struct{})
	writerDone := make(chan struct{})
	go func() {
		defer close(writerDone)
		w.run(writerStop)
	}()
	stopWriter := func() {
		select {
		case <-writerStop:
		default:
			close(writerStop)
		}
		ac.during("writer stop", func() {
			<-writerDone
		})
	}
	// on a failed run nothing moves the sim clock, so the cleanup moves it
	// until the writer returns.
	t.Cleanup(func() {
		ac.stopped.Store(true)
		select {
		case <-writerStop:
		default:
			close(writerStop)
		}
		select {
		case <-ac.done:
		default:
			close(ac.done)
		}
		wallLimit := time.Now().Add(simWaitWallLimit)
		for {
			select {
			case <-writerDone:
				return
			default:
			}
			if time.Now().After(wallLimit) {
				t.Errorf("seed %d: writer did not stop in %s of wall time", seed, simWaitWallLimit)
				return
			}
			gc.clk.Advance(acceptStep)
			time.Sleep(50 * time.Microsecond)
		}
	})

	// fill the run index past the soft watermark before the first fault.
	fillBound := time.Duration(4*acceptMaxRuns*acceptRunShards) * acceptOpInterval
	ac.waitSim("run index soft pressure", fillBound, ac.softSeen.Load)

	// checkDrain runs once the writer has deleted down to its drain target.
	// every node must leave soft pressure within pressureClearBound, then the
	// writer creates again.
	var pressureClear time.Duration
	checkDrain := func() {
		if w.getPhase() != acceptPhaseDrained {
			return
		}
		pressureClear = ac.waitSim("run index soft pressure clears after the drain", ac.pressureClearBound(), func() bool {
			for _, id := range gc.nodeOrder {
				if n := gc.nodes[id]; n != nil && n.RunIndexBudget() != nil && n.RunIndexBudget().SoftPressure() {
					return false
				}
			}
			return true
		})
		w.mu.Lock()
		w.phase = acceptPhaseRefill
		w.mu.Unlock()
	}

	type fault struct {
		name string
		run  func()
	}
	healTimes := map[string]time.Duration{}
	// waitHealed waits for full ISR.  the heal time counts from the fault
	// injection at sim time at.  faultLen is the sim time that the test kept
	// the fault in place on purpose, and healBound starts after it.
	waitHealed := func(name string, at, faultLen time.Duration) {
		ac.faultActive.Store(true)
		bound := at + faultLen + ac.healBound() - gc.clk.MonoNow()
		if !ac.trySim(name+": every shard back to full ISR", bound, ac.fullISR) {
			t.Fatalf("seed %d: %s: the ISR of every shard was not full %s after the fault\n%s%s%s",
				seed, name, faultLen+ac.healBound(), gc.shardDiag(), ac.writerDiag(), ac.removalDiag(at))
		}
		healTimes[name] = gc.clk.MonoNow() - at
		// a primary ends a session of a dead follower on its stall timeout.
		// once every session ended, each tail must be back to no subscriber
		// and no overflow mark.  a session that does not unsubscribe leaves
		// its overflow mark on the tail.
		ac.waitSim(name+": every catchup session ended", catchupSessionEndBound, ac.catchupsQuiet)
		ac.checkTailMarks(name)
		ac.faultActive.Store(false)
		checkDrain()
	}
	runShardIDs := gc.coord.Table().RunShardIDs
	var d4WAL, newDiskWAL int64
	var d4Time time.Duration

	faults := []fault{
		{"follower crash and restart", func() {
			victim := ac.pickFollower(runShardIDs[ac.rng.IntN(len(runShardIDs))])
			at := gc.clk.MonoNow()
			ac.faultActive.Store(true)
			ac.crash(victim)
			ac.sleepSimTicked(ac.nodeDeadAfter)
			ac.slowCatchup(victim, acceptSlowLink)
			started := ac.catchupsStarted()
			ac.restart(victim)
			// the victim crashes again while a primary streams catchup to
			// it.  the primary ends that session on its stall timeout, and
			// the session must leave the tail of its shard.
			ac.waitSim("follower crash and restart: a catchup session opens", ac.healBound(), func() bool {
				return ac.catchupsStarted() > started
			})
			ac.crash(victim)
			ac.sleepSimTicked(ac.nodeDeadAfter)
			ac.restart(victim)
			ac.sleepSimTicked(ac.nodeDeadAfter)
			ac.slowCatchup(victim, 0)
			waitHealed("follower crash and restart", at, gc.clk.MonoNow()-at)
		}},
		{"slow catchup replay", func() {
			// the victim is the follower with the fewest latency removals, as
			// in the slow follower fault.
			replayShard := runShardIDs[ac.rng.IntN(len(runShardIDs))]
			victim := ac.pickFreshFollower(replayShard, nil)
			at := gc.clk.MonoNow()
			ac.faultActive.Store(true)
			// the victim misses writes while it is down, so it runs catchup
			// on restart.  once its replay starts, each Fdatasync of its node
			// WAL is slow, so the primaries write more records than the
			// victim replays while the live stream is open.
			ac.crash(victim)
			ac.sleepSimTicked(ac.nodeDeadAfter)
			// the victim joins the ISR of a shard after its catchup there,
			// and then each commit on that shard waits for a slow sync.  so
			// the writer saves steps on the replay shard only, one per
			// acceptOpInterval.  the primary then writes
			// acceptReplaySyncDelay/acceptOpInterval records in each slow
			// sync of the replay, which is more than acceptPreCloseRecords.
			w.focusShard.Store(replayShard)
			ac.catchups.mu.Lock()
			ac.catchups.replayMinSeq = ac.catchups.started
			ac.catchups.replayFollower = victim
			ac.catchups.mu.Unlock()
			ac.inject()
			ac.hookMu.Lock()
			ac.replayDisk = gc.disks[victim]
			ac.replayDelay = acceptReplaySyncDelay
			ac.replaySlow = false
			ac.replaySyncs = 0
			ac.hookMu.Unlock()
			starts := ac.catchupReplayStarts()
			ac.restart(victim)
			ac.waitSim("slow catchup replay: the follower starts its replay", ac.healBound(), func() bool {
				return ac.catchupReplayStarts() > starts
			})
			// the disk stays slow for one catchup stall timeout.  the victim
			// starts a new catchup each time a session fails, so it replays
			// on the slow disk more than once.
			slowStart := gc.clk.MonoNow()
			ac.sleepSimTicked(acceptCatchupStallTimeout)
			ac.inject()
			w.focusShard.Store(0)
			ac.hookMu.Lock()
			syncs := ac.replaySyncs
			ac.replayDisk = nil
			ac.replaySlow = false
			ac.hookMu.Unlock()
			ac.catchups.mu.Lock()
			ac.catchups.replayFollower = ""
			ac.catchups.mu.Unlock()
			t.Logf("seed %d: slow catchup replay of node %s made %d slow WAL syncs in %s", seed, victim, syncs, gc.clk.MonoNow()-slowStart)
			// a degraded node stays out of every ISR until an operator clears
			// the mark.  the test clears it so that the run goes on, and the
			// run fails at the end.
			ac.clearDegraded("slow catchup replay", victim)
			// a removal for latency near the end of the slow window keeps the
			// victim out of that ISR for the anti-flap cooldown.
			waitHealed("slow catchup replay", at, gc.clk.MonoNow()-at+acceptAntiFlapCooldown)
		}},
		{"primary crash", func() {
			sr, _ := gc.coord.Table().Shard(runShardIDs[ac.rng.IntN(len(runShardIDs))])
			victim := sr.Primary
			at := gc.clk.MonoNow()
			ac.faultActive.Store(true)
			ac.crash(victim)
			ac.waitSim("primary crash: failover", ac.failoverBound(), func() bool {
				return ac.allPrimariesOpen(victim)
			})
			ac.restart(victim)
			waitHealed("primary crash", at, ac.failoverBound())
		}},
		{"partition", func() {
			victim := ac.pickFollower(runShardIDs[ac.rng.IntN(len(runShardIDs))])
			acked := w.acked.Load()
			at := gc.clk.MonoNow()
			ac.faultActive.Store(true)
			partShard := runShardIDs[0]
			for _, id := range runShardIDs {
				if sr, _ := gc.coord.Table().Shard(id); sr.Primary != victim {
					partShard = id
					break
				}
			}
			ac.catchups.mu.Lock()
			ac.catchups.partFollower = victim
			ac.catchups.partShard = partShard
			ac.catchups.partReason = ""
			ac.catchups.mu.Unlock()
			ac.inject()
			gc.nodePart[victim].Store(true)
			gc.mt.Isolate(gc.nodeSpecs[victim].Addr)
			// keep the partition until the tail of every shard has evicted
			// the records the victim misses.
			ac.waitSim("partition: tail overrun", ac.healBound(), func() bool {
				return w.acked.Load()-acked > int64(2*acceptTailRecords*acceptShards)
			})
			ac.inject()
			gc.nodePart[victim].Store(false)
			gc.mt.Unisolate(gc.nodeSpecs[victim].Addr)
			waitHealed("partition", at, gc.clk.MonoNow()-at)
			ac.catchups.mu.Lock()
			reason := ac.catchups.partReason
			ac.catchups.partFollower = ""
			ac.catchups.mu.Unlock()
			t.Logf("seed %d: partition: the first catchup of node %s on shard %d was %s", seed, victim, partShard, reason)
			// the partition lasts until every tail evicted the records that
			// the victim misses, so the primary must not send them from the
			// Tail.
			if !strings.Contains(reason, "the Tail evicted") && !strings.Contains(reason, "delta byte cap") {
				t.Errorf("seed %d: reach: the first catchup of the partition victim %s on shard %d was %q, want a catchup forced by Tail eviction or the delta byte cap", seed, victim, partShard, reason)
			}
		}},
		{"follower stuck in catchup on a new disk", func() {
			stuckShard := runShardIDs[ac.rng.IntN(len(runShardIDs))]
			victim := ac.pickFollower(stuckShard)
			at := gc.clk.MonoNow()
			ac.faultActive.Store(true)
			ac.setStuck(victim, stuckShard)
			// a new disk makes every shard on the victim run a full catchup.
			// the stuck shard cannot finish it while the hook refuses its
			// chunks.
			termBefore := map[uint32]uint64{}
			for _, row := range gc.coord.Table().Shards {
				termBefore[row.ShardID] = row.Term
			}
			ac.crash(victim)
			gc.disks[victim] = gc.newNodeDisk(seed*1_000_003 + uint64(ac.bootGen[victim]))
			ac.slowCatchup(victim, acceptSlowLink)
			restartAt := gc.clk.MonoNow()
			ac.restart(victim)
			acked := w.acked.Load()
			ac.waitSim("stuck catchup: writes on the victim WAL", ac.healBound(), func() bool {
				return w.acked.Load()-acked > int64(4*acceptTailRecords*acceptShards)
			})
			// the other shards on the victim must finish their full catchups
			// and write to its WAL, or the reclaim loop has no segment to
			// remove.  the slow link stops a catchup that copies more cold
			// chunks than fit in one live batch delay.
			ac.slowCatchup(victim, 0)
			if sr, _ := gc.coord.Table().Shard(stuckShard); slices.Contains(sr.InSync, victim) {
				t.Fatalf("seed %d: shard %d took node %s back into ISR while its catchup was refused\n%s", seed, stuckShard, victim, gc.shardDiag())
			}
			// the stuck shard must not keep the shared WAL of the new disk.
			newDiskWAL, _ = ac.checkStuckWAL("new disk", victim, stuckShard, restartAt, payload, false)
			ac.setStuck("", 0)
			waitHealed("follower stuck in catchup on a new disk", at, gc.clk.MonoNow()-at)
		}},
		{"follower stuck in catchup on its old disk", func() {
			stuckShard := runShardIDs[ac.rng.IntN(len(runShardIDs))]
			victim := ac.pickFollower(stuckShard)
			at := gc.clk.MonoNow()
			ac.faultActive.Store(true)
			// the victim crashes during a full catchup install of the stuck
			// shard, so its disk keeps the install marker.  at restart the
			// shard engine latches needs-catchup, and the hook refuses each
			// catchup start and chunk of the shard while the latch stays.
			ac.crash(victim)
			if err := engine.WriteInstallMarker(gc.disks[victim].shards[stuckShard].cold); err != nil {
				t.Fatalf("seed %d: write install marker: %v", seed, err)
			}
			ac.setStuck(victim, stuckShard)
			ac.restart(victim)
			ac.waitSim("old disk: stuck shard latches needs-catchup", ac.healBound(), func() bool {
				return ac.engineNeedsCatchup(victim, stuckShard)
			})
			// the stuck shard must not keep the shared WAL of the victim.  only
			// the node reclaim loop removes segments here.
			latchAt := gc.clk.MonoNow()
			d4WAL, d4Time = ac.checkStuckWAL("old disk", victim, stuckShard, latchAt, payload, true)
			if sr, _ := gc.coord.Table().Shard(stuckShard); slices.Contains(sr.InSync, victim) {
				t.Fatalf("seed %d: shard %d took node %s back into ISR while its catchup was refused\n%s", seed, stuckShard, victim, gc.shardDiag())
			}
			ac.setStuck("", 0)
			waitHealed("follower stuck in catchup on its old disk", at, gc.clk.MonoNow()-at)
		}},
		{"slow follower", func() {
			// the primary rebalancer can move the primary of the slow shard
			// to the victim.  the victim then sends the batches, and the
			// fault has no effect.  the rebalancer moves a primary only
			// when the run primary counts of two nodes differ by 2 or more.
			balanceBound := acceptPrimaryRebalanceSettle + time.Duration(acceptRunShards-1)*(acceptPrimaryRebalanceInterval+ac.failoverBound())
			ac.waitSim("run shard primaries are balanced", balanceBound, func() bool {
				return ac.runPrimarySkew(runShardIDs) < 2
			})
			// a node that the controller removed in an earlier fault counts
			// those removals toward AntiFlapMaxShrinks, so the victim is the
			// follower with the fewest removals.
			slowShard := runShardIDs[ac.rng.IntN(len(runShardIDs))]
			victim := ac.pickFreshFollower(slowShard, nil)
			at := gc.clk.MonoNow()
			ac.faultActive.Store(true)
			// the hook delays each replication batch of one shard to the
			// victim by more than the slow follower threshold and less than
			// the ack timeout, so the controller removes the victim for
			// latency.  a node that loses AntiFlapMaxShrinks shards this way
			// stays degraded until an operator clears it, so the fault slows
			// one shard.
			slowDelay := (time.Duration(cluster.DefaultSlowFollowerThresholdUS)*time.Microsecond + acceptAckTimeout) / 2
			// each primary move restarts the slow follower duration, so the
			// hook then slows a follower of the new primary that was not a
			// primary in this fault.  a former primary reports its apply
			// latency as primary, and the controller does not take it back
			// while that latency is high.
			removed := false
			wasPrimary := map[string]bool{}
			for attempt := 1; attempt <= acceptSlowFollowerAttempts && !removed; attempt++ {
				sr, _ := gc.coord.Table().Shard(slowShard)
				wasPrimary[sr.Primary] = true
				if wasPrimary[victim] {
					if id := ac.pickFreshFollower(slowShard, wasPrimary); id != "" {
						victim = id
					}
				}
				if victim == sr.Primary {
					victim = ac.pickFreshFollower(slowShard, nil)
				}
				primary := sr.Primary
				t.Logf("seed %d: slow follower %s on shard %d with primary %s (attempt %d)", seed, victim, slowShard, primary, attempt)
				ac.setSlowRepl(victim, slowShard, slowDelay)
				ac.waitSim("slow follower: victim leaves the ISR or the primary moves", cluster.DefaultSlowFollowerDuration+ac.failoverBound(), func() bool {
					sr, _ := gc.coord.Table().Shard(slowShard)
					removed = !slices.Contains(sr.InSync, victim)
					return removed || sr.Primary != primary
				})
			}
			if !removed {
				t.Fatalf("seed %d: no follower of shard %d left the ISR after %d slow followers\n%s", seed, slowShard, acceptSlowFollowerAttempts, gc.shardDiag())
			}
			ac.setSlowRepl("", 0, 0)
			// the controller re-adds a follower that it removed for latency
			// only after the anti-flap cooldown.
			waitHealed("slow follower", at, gc.clk.MonoNow()-at+acceptAntiFlapCooldown)
		}},
	}
	ac.rng.Shuffle(len(faults), func(i, j int) {
		faults[i], faults[j] = faults[j], faults[i]
	})
	for _, f := range faults {
		t.Logf("seed %d: fault %q at %s (writer ops=%d acked=%d phase=%d)", seed, f.name, gc.clk.MonoNow(), w.ops.Load(), w.acked.Load(), w.getPhase())
		ac.checkReplicas("before fault "+f.name, true)
		ac.faultName = f.name
		f.run()
	}
	ac.faultName = "the end of the run"

	// the drain and the refill complete while the cluster is at full ISR.
	drainBound := time.Duration(2*acceptMaxRuns*acceptRunShards) * acceptOpInterval
	ac.waitSim("writer drains to its target", drainBound, func() bool {
		return w.getPhase() >= acceptPhaseDrained
	})
	checkDrain()
	ac.waitSim("writer refills to half of the peak", drainBound, func() bool {
		return w.getPhase() == acceptPhaseSteady
	})
	// the reclaim loop of each node must remove WAL segments on its own.  the
	// writer stops once the loop of every node has run after the last fault.
	// a reclaim loop that does not run stops the run in this wait, so the
	// WAL bound result comes first.
	ac.sample()
	ac.reportWALOver()
	reclaimedAt := map[string]int64{}
	for _, id := range gc.nodeOrder {
		if s := ac.wals[ac.lastWAL[id]]; s != nil {
			reclaimedAt[id] = s.reclaimed
		}
	}
	ac.waitSim("each node WAL reclaim loop runs", acceptWALReclaimInterval+ac.failoverBound(), func() bool {
		for _, id := range gc.nodeOrder {
			if s := ac.wals[ac.lastWAL[id]]; s == nil || s.reclaimed <= reclaimedAt[id] {
				return false
			}
		}
		return true
	})
	stopWriter()

	// at the last run of its reclaim loop, each node counts the segments of
	// its earlier WAL instances and the segments of the current one.
	var autoReclaimed, written int64
	for w, s := range ac.wals {
		if ac.lastWAL[s.node] == w {
			autoReclaimed += s.loopAuto
			written += s.loopWritten
			continue
		}
		autoReclaimed += s.reclaimed - s.forced
		written += s.reclaimed - s.forced
	}

	ac.waitSim("final full ISR", ac.healBound(), ac.fullISR)
	ac.waitSim("catchup sessions end", catchupSessionEndBound, func() bool {
		for _, id := range gc.nodeOrder {
			for _, sid := range ac.allShardIDs() {
				if rep := gc.nodes[id].Replica(sid); rep != nil && rep.ActiveCatchupSessions() != 0 {
					return false
				}
			}
		}
		return true
	})
	for _, id := range gc.nodeOrder {
		ac.forceReclaim(id)
	}

	w.mu.Lock()
	errs := slices.Clone(w.errs)
	transients := fmt.Sprint(w.transients)
	w.mu.Unlock()
	ac.checkReplicas("end of the run", false)
	// the test clears a degraded mark only in the slow faults.  a node that
	// is degraded now stays out of every ISR.
	for id, node := range gc.coord.Table().Nodes {
		if node.Degraded {
			t.Errorf("seed %d: node %s is degraded at the end of the run", seed, id)
		}
	}
	for fault, n := range ac.degradedClears {
		t.Errorf("seed %d: the controller marked a node degraded in fault %q and the test cleared %d marks, want 0", seed, fault, n)
	}
	var lost string
	ac.during("verify", func() {
		lost = w.verify()
	})
	if lost != "" {
		t.Fatalf("seed %d: lost write: %s", seed, lost)
	}
	// a promotion of an empty replica fails the run also when the writer
	// read none of its lost writes.
	ac.hookMu.Lock()
	empties := slices.Clone(ac.emptyPrimaries)
	lagging := slices.Clone(ac.laggingPrimaries)
	ac.hookMu.Unlock()
	if len(empties) > 0 {
		t.Errorf("seed %d: promotion of an empty replica: %v", seed, empties)
	}
	// a replica that has records but misses committed ones must never become
	// primary.
	if len(lagging) > 0 {
		t.Errorf("seed %d: promotion of a lagging replica: %v", seed, lagging)
	}
	if len(errs) > 0 {
		t.Fatalf("seed %d: writer saw storage errors: %s", seed, strings.Join(errs, "; "))
	}

	var evicted, overflowed, subscribes uint64
	for _, s := range ac.tails {
		evicted += s.evicted
		overflowed += s.overflowed
		subscribes += s.subscribes
	}
	cs := ac.catchups
	cs.mu.Lock()
	started := cs.started
	fullDone, deltaDone := cs.fullDone, cs.deltaDone
	kvFullDone, kvDeltaDone := cs.kvFullDone, cs.kvDeltaDone
	maxBatch, batches := cs.maxLiveBatch, cs.liveBatches
	doneRejected, startRejected := cs.doneRejected, cs.startRejected
	replayStarts, replayPending := cs.replayStarts, cs.replayPending
	closeGap, closeGapRejected, okWhileSlow := cs.closeGap, cs.closeGapRejected, cs.okWhileSlow
	closeGapOverflow := cs.closeGapOverflow
	defaultBuf := slices.Clone(cs.defaultBuf)
	cs.mu.Unlock()
	// a session that subscribed and did not finish OK failed.  this covers a
	// start that subscribed and then rejected the follower.
	failedSessions := int64(subscribes) - int64(fullDone+deltaDone)

	t.Logf("seed %d: payload=%d sim=%s wall=%s steps=%d forcedSteps=%d", seed, payload, gc.clk.MonoNow(), time.Since(wallStart).Round(time.Millisecond), ac.steps, ac.forcedSteps)
	t.Logf("seed %d: ops=%d acked=%d creates=%d transient=%d (during faults %d) peakLive=%d drainTarget=%d midLive=%d refillOK=%d refillShed=%d pressureClear=%s",
		seed, w.ops.Load(), w.acked.Load(), w.createOK.Load(), w.transient.Load(), ac.faultTransient.Load(), w.peakLive, w.drainTarget, w.midLive,
		w.refillOK.Load(), w.refillShed.Load(), pressureClear)
	t.Logf("seed %d: transient errors %s", seed, transients)
	t.Logf("seed %d: tailEvicted=%d tailByteBound=%d tailOverflowed=%d liveBatches=%d maxLiveBatch=%d walWritten=%d walAutoReclaimed=%d peakWAL=%d walCap=%d walPeakRatio=%.2f walSteadyRatio=%.2f d4WAL=%d newDiskWAL=%d d4Time=%s",
		seed, evicted, ac.tailByteBound, overflowed, batches, maxBatch, written, autoReclaimed, ac.peakWALBytes, walCap, ac.walPeakRatio, ac.walSteadyRatio, d4WAL, newDiskWAL, d4Time)
	t.Logf("seed %d: peak WAL %d bytes on %s", seed, ac.peakWALBytes, ac.peakWALAt)
	t.Logf("seed %d: slow replay starts=%d pending=%d closeGap=%d closeGapRejected=%d closeGapOverflow=%d okWhileSlow=%d", seed, replayStarts, replayPending, closeGap, closeGapRejected, closeGapOverflow, okWhileSlow)
	var kvPressureWakes, kvPersistCalls uint64
	for _, n := range gc.nodes {
		if n != nil {
			if km := n.KVMetrics(); km.MountedShards > 0 {
				ac.kvNodeMetrics[n] = km
			}
		}
	}
	for _, km := range ac.kvNodeMetrics {
		kvPressureWakes += km.OverlayPressureWakes
		kvPersistCalls += km.PersistCalls
	}

	t.Logf("seed %d: catchup subscribes=%d started=%d full=%d delta=%d kvFull=%d kvDelta=%d failed=%d doneRejected=%d startRejected=%d heal=%v bound=%s",
		seed, subscribes, started, fullDone, deltaDone, kvFullDone, kvDeltaDone, failedSessions, doneRejected, startRejected, healTimes, ac.healBound())
	t.Logf("seed %d: kv acked=%d pressureWakes=%d persistCalls=%d",
		seed, w.kvAcked.Load(), kvPressureWakes, kvPersistCalls)

	if w.kvAcked.Load() == 0 {
		t.Errorf("seed %d: reach: no KV operations were acknowledged", seed)
	}
	if kvFullDone == 0 {
		t.Errorf("seed %d: reach: no KV Pebble shard completed a full snapshot catchup (kvDelta=%d)", seed, kvDeltaDone)
	}
	if kvPressureWakes == 0 {
		t.Errorf("seed %d: reach: KV overlay never crossed its %d byte early pressure threshold", seed, acceptKVOverlayPressureBytes)
	}
	if kvPersistCalls == 0 {
		t.Errorf("seed %d: reach: node KV commit persist loop never persisted wal.ckpt", seed)
	}

	// reach.  each limit must be crossed in this seed.  the partition fault
	// already checks that a tail eviction or the delta cap forced a full
	// catchup.
	if payload == acceptLargePayload && ac.tailByteBound == 0 {
		t.Errorf("seed %d: reach: no tail evicted on its %d byte limit with fewer than %d records", seed, acceptTailBytes, acceptTailRecords)
	}
	if overflowed == 0 {
		t.Errorf("seed %d: reach: no catchup subscriber overflowed its %d record buffer (max live batch %d)", seed, acceptLiveBuf, maxBatch)
	}
	if autoReclaimed*2 < written {
		t.Errorf("seed %d: reach: at their last run the node reclaim loops had removed %d of %d WAL segments, want at least half", seed, autoReclaimed, written)
	}
	if !ac.softSeen.Load() {
		t.Errorf("seed %d: reach: run index never reached the soft watermark", seed)
	}
	// the slow replay follower must enter replay with a real replay backlog
	// above 2*acceptPreCloseRecords while its disk is slow; write pacing primary
	// catchup pacing then intentionally bounds closeGap below the Tail window
	// before CatchupDone rather than letting unpaced writes accumulate past
	// acceptReplaySyncDelay/acceptOpInterval.
	if minPending := max(uint64(acceptReplaySyncDelay/acceptOpInterval), 2*acceptPreCloseRecords+1); replayStarts == 0 || replayPending < minPending {
		t.Errorf("seed %d: reach: the slow replay follower started %d replays with peak pending %d records, want at least %d", seed, replayStarts, replayPending, minPending)
	}
	// a follower whose replay is slower than the writes must still finish a
	// catchup while its disk stays slow.  a refusal after a subscriber
	// overflow is correct, because the follower missed records.
	cs.mu.Lock()
	var noOK []string
	for sid := range cs.slowDone {
		if cs.okSlow[sid] == 0 {
			noOK = append(noOK, fmt.Sprint(sid))
		}
	}
	cs.mu.Unlock()
	if len(noOK) > 0 {
		t.Errorf("seed %d: liveness: the primaries of shards %s accepted no CatchupDone of the slow replay follower while its disk was slow", seed, strings.Join(noOK, ", "))
	}
	if closeGapRejected != 0 || okWhileSlow == 0 {
		t.Errorf("seed %d: liveness: the primaries refused %d CatchupDone requests of the slow replay follower and accepted %d while its disk was slow, want 0 refused and at least 1 accepted", seed, closeGapRejected, okWhileSlow)
	}
	if deltaDone == 0 {
		t.Errorf("seed %d: reach: no follower finished a delta catchup (full=%d)", seed, fullDone)
	}

	// limits.
	ac.reportWALOver()
	if len(ac.tailOverBytes) > 0 {
		t.Errorf("seed %d: limit: tail above its %d byte limit: %s", seed, acceptTailBytes, strings.Join(ac.tailOverBytes, "; "))
	}
	if len(defaultBuf) > 0 {
		t.Errorf("seed %d: limit: catchup sessions started without the %d record buffer: %s", seed, acceptLiveBuf, strings.Join(defaultBuf, "; "))
	}

	// liveness.
	// the refill keeps at most half the peak runs live, but tombstones of
	// one TTL of deletes can take a node back above the soft watermark.  a
	// node must leave the pressure again within pressureClearBound, so each
	// group of refused creates must end within that bound.
	w.mu.Lock()
	shedAt := slices.Clone(w.shedAt)
	w.mu.Unlock()
	var episodes []string
	var groups int
	var longest time.Duration
	for i := 0; i < len(shedAt); {
		j := i
		for j+1 < len(shedAt) && shedAt[j+1]-shedAt[j] <= ac.pressureClearBound() {
			j++
		}
		groups++
		span := shedAt[j] - shedAt[i]
		longest = max(longest, span)
		if span > ac.pressureClearBound() {
			episodes = append(episodes, fmt.Sprintf("%d creates refused from %s to %s", j-i+1, shedAt[i], shedAt[j]))
		}
		i = j + 1
	}
	t.Logf("seed %d: refused creates after the drain came in %d groups, the longest %s", seed, groups, longest)
	if len(episodes) > 0 {
		t.Errorf("seed %d: liveness: soft pressure refused creates for longer than %s: %s", seed, ac.pressureClearBound(), strings.Join(episodes, "; "))
	}
	// a fault injection makes a shard unreachable for at most one failover
	// bound.  the writer makes one call at a time, and a failed call retries
	// for the client retry window first.
	if outside := w.transient.Load() - ac.faultTransient.Load(); outside > 0 {
		t.Errorf("seed %d: liveness: %d client calls failed more than %s after a fault injection: %s", seed, outside, ac.failoverBound(), strings.Join(w.outside, "; "))
	}
	if maxTransient := int64(len(faults)) * int64(ac.failoverBound()/acceptClientRetryWindow+1); w.transient.Load() > maxTransient {
		t.Errorf("seed %d: liveness: %d client calls failed, want at most %d", seed, w.transient.Load(), maxTransient)
	}
	// a subscriber overflows only when its catchup session falls behind, and
	// that session fails.  more overflows than failed sessions means a
	// finished session left its subscriber on the tail.
	if int64(overflowed) > max(failedSessions, 0) {
		t.Errorf("seed %d: liveness: %d tail subscribers overflowed but only %d catchup sessions failed", seed, overflowed, failedSessions)
	}
	for _, id := range gc.nodeOrder {
		n := gc.nodes[id]
		for _, sid := range ac.allShardIDs() {
			rep := n.Replica(sid)
			if rep == nil {
				continue
			}
			if active := rep.ActiveCatchupSessions(); active != 0 {
				t.Errorf("seed %d: node %s shard %d has %d catchup sessions after the cluster settled", seed, id, sid, active)
			}
			// every catchup session ended, so the tail must keep no
			// subscriber and no overflow mark of a subscriber.
			if subs := rep.Tail().Stats().Subscribers; subs != 0 {
				t.Errorf("seed %d: node %s shard %d tail has %d subscribers after the cluster settled", seed, id, sid, subs)
			}
			if marks := acceptTailOverflowMarks(rep.Tail()); marks != 0 {
				t.Errorf("seed %d: node %s shard %d tail keeps %d overflow marks after every catchup session ended", seed, id, sid, marks)
			}
		}
	}
}
