package cluster

import (
	"context"
	"errors"
	"flag"
	"fmt"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/inngest/inngest/pkg/experimental/statestore/record"
	"github.com/inngest/inngest/pkg/experimental/statestore/record/engine"
	"github.com/inngest/inngest/pkg/experimental/statestore/record/engine/cold"
	"github.com/inngest/inngest/pkg/experimental/statestore/sim"
	"github.com/inngest/inngest/pkg/experimental/statestore/wal"
	"github.com/oklog/ulid/v2"
)

var flagCatchupKnown = flag.Bool("statestore.catchup.known", false,
	"run the catchup liveness checks for known limitations, which fail on the current code")

const (
	// livenessLiveBuf is the CatchupLiveBufSize of the primary.  every test
	// writes at least twice this number of records after the follower closes
	// the live stream.
	livenessLiveBuf = 8
	// livenessTailRecords is the TailMaxRecords of the primary.  the backlog
	// that the follower replays is many times this number of records.
	livenessTailRecords = 8 * livenessLiveBuf
	// livenessStallTimeout is the CatchupStallTimeout of both nodes.  one
	// write on the primary and one wait for a live stream must finish within
	// this time of wall time.
	livenessStallTimeout = 5 * time.Second
	// livenessCallBudget is the wall time for one RunCatchup call.  it is
	// the primary watchdog window after all files are served.
	livenessCallBudget = 4 * livenessStallTimeout
	// livenessTestBudget is the wall time for all work of one test.
	livenessTestBudget = 4 * livenessCallBudget
	// livenessLeaseTTL is the primary lease that the tests renew while they
	// move the sim clock.
	livenessLeaseTTL = 30 * time.Second
	// livenessLargeRecord is the default event size of one large write.  a
	// gap above maxCatchupInlineDeltaBytes then needs few records.
	livenessLargeRecord = 256 << 10
)

type livenessNode struct {
	id            string
	addr          string
	eng           *engine.Engine
	walCoord      *wal.NodeWALCoordinator
	walFS, coldFS *sim.SimFS
	replica       *Replica
}

func (n *livenessNode) close() {
	n.replica.Stop()
	_ = n.eng.Close()
	_ = n.walCoord.Close()
}

func newLivenessNode(
	t *testing.T,
	nodeID string,
	seed uint64,
	clk *sim.SimClock,
	coord Coordinator,
	mt *MemTransport,
	onPeerNeedCatchup func(peerID string, ack ReplAckMsg),
) *livenessNode {
	t.Helper()
	return openLivenessNode(t, nodeID, sim.NewSimFS(sim.NewRand(seed)), sim.NewSimFS(sim.NewRand(seed+100)), clk, coord, mt, onPeerNeedCatchup)
}

func openLivenessNode(t *testing.T, nodeID string, walFS, coldFS *sim.SimFS, clk *sim.SimClock,
	coord Coordinator, mt *MemTransport, onPeerNeedCatchup func(string, ReplAckMsg)) *livenessNode {
	t.Helper()
	w, err := wal.Open(walFS,
		wal.WithClock(clk),
		wal.WithPerShardLSN(true),
		wal.WithSegmentBytes(8<<20),
	)
	if err != nil {
		t.Fatalf("open wal %s: %v", nodeID, err)
	}
	walCoord := wal.NewNodeWALCoordinator(w, clk)
	reclaimer := NewDeferredReclaimer()
	eng, err := engine.New(
		engine.WithClock(clk),
		engine.WithShardID(1),
		engine.WithArenaBytes(64<<20),
		engine.WithMaxOverflowBytes(64<<20),
		engine.WithMaxRuns(1<<14),
		engine.WithColdStore(coldFS, cold.WithSyncIO(true)),
		engine.WithSharedWAL(walCoord),
		engine.WithReclaimHookWithLSN(reclaimer.Hook),
		engine.WithCommitTracking(true),
		engine.WithStartFenced(true),
		engine.WithKeyTTL(24*time.Hour),
	)
	if err != nil {
		_ = walCoord.Close()
		t.Fatalf("new engine %s: %v", nodeID, err)
	}
	addr := nodeID + ":9000"
	rep, err := NewReplica(ReplicaConfig{
		ShardID:             1,
		Kind:                ShardKindRun,
		NodeID:              nodeID,
		BootID:              "boot-" + nodeID,
		SelfAddr:            addr,
		Clock:               clk,
		WALCoord:            walCoord,
		Coordinator:         coord,
		Transport:           mt.Client(addr),
		Engine:              eng,
		DeferredReclaimer:   reclaimer,
		TailMaxRecords:      livenessTailRecords,
		CatchupLiveBufSize:  livenessLiveBuf,
		CatchupStallTimeout: livenessStallTimeout,
		OnPeerNeedCatchup:   onPeerNeedCatchup,
	})
	if err != nil {
		_ = eng.Close()
		_ = walCoord.Close()
		t.Fatalf("new replica %s: %v", nodeID, err)
	}
	mt.Register(addr, rep.HandleRPC)
	return &livenessNode{
		id:       nodeID,
		addr:     addr,
		eng:      eng,
		walCoord: walCoord,
		walFS:    walFS, coldFS: coldFS,
		replica: rep,
	}
}

// livenessStart is one CatchupStart request that the primary answered.
type livenessStart struct {
	deltaAttempt bool
	ok           bool
	deltaMode    bool
	deltaStream  bool
	deltaBytes   int
}

// livenessCluster is a primary and one follower that is not in InSync.  the
// primary RPC handler is wrapped so that the test sees every catchup session
// and writes on the primary while the follower copies chunks and sends
// CatchupDone.
type livenessCluster struct {
	t        *testing.T
	ctx      context.Context
	clk      *sim.SimClock
	coord    *MemCoordinator
	mt       *MemTransport
	primary  *livenessNode
	follower *livenessNode
	w        *livenessWriter

	// needCatchup counts the NeedCatchup reports of the primary replicator.
	// it stays 0 when the cluster is made without the OnPeerNeedCatchup
	// callback, which is how Node configures a replica.
	needCatchup atomic.Int32

	// liveBatchHook, when set, runs on the follower before each live batch.
	liveBatchHook atomic.Pointer[func()]
	// afterDone, when set, runs on the primary after a CatchupDone that
	// succeeded and before the follower gets the answer.
	afterDone atomic.Pointer[func()]

	mu      sync.Mutex
	starts  []livenessStart
	doneErr []string
}

func newLivenessCluster(t *testing.T, wireNeedCatchup bool) *livenessCluster {
	t.Helper()
	ctx, cancel := context.WithTimeout(context.Background(), livenessTestBudget)
	t.Cleanup(cancel)
	clk := sim.NewSimClock(time.Unix(1_700_000_000, 0))
	coord := NewMemCoordinator(clk)
	t.Cleanup(func() { _ = coord.Close() })
	mt := NewMemTransport(clk)
	cl := &livenessCluster{
		t:     t,
		ctx:   ctx,
		clk:   clk,
		coord: coord,
		mt:    mt,
	}
	var onNeed func(string, ReplAckMsg)
	if wireNeedCatchup {
		onNeed = func(string, ReplAckMsg) { cl.needCatchup.Add(1) }
	}
	n1 := newLivenessNode(t, "node-1", 21001, clk, coord, mt, onNeed)
	n2 := newLivenessNode(t, "node-2", 21002, clk, coord, mt, onNeed)
	t.Cleanup(n1.close)
	t.Cleanup(n2.close)

	tbl, err := coord.Propose(ctx, Command{
		Type: CmdInit,
		Nodes: []NodeRow{
			{
				ID:     n1.id,
				Addr:   n1.addr,
				AZ:     "az-a",
				BootID: "boot-" + n1.id,
			},
			{
				ID:     n2.id,
				Addr:   n2.addr,
				AZ:     "az-b",
				BootID: "boot-" + n2.id,
			},
		},
		RF:           2,
		NumRunShards: 1,
	})
	if err != nil {
		t.Fatalf("CmdInit: %v", err)
	}
	row, _ := tbl.Shard(1)
	cl.primary, cl.follower = n1, n2
	if row.Primary == n2.id {
		cl.primary, cl.follower = n2, n1
	}
	cl.shrinkFollower()
	cl.renewLease()
	cl.w = &livenessWriter{
		cl:        cl,
		nextID:    1 << 20,
		largeSize: livenessLargeRecord,
	}
	mt.Register(cl.primary.addr, cl.primaryHandler)
	mt.Register(cl.follower.addr, cl.followerHandler)
	return cl
}

// shrinkFollower removes the follower from InSync.  the next catchup is the
// only way for the follower to get back into InSync.
func (cl *livenessCluster) shrinkFollower() {
	cl.t.Helper()
	row, _ := cl.coord.Table().Shard(1)
	tbl, err := cl.coord.Propose(cl.ctx, Command{
		Type:           CmdShrinkInSync,
		ShardID:        1,
		ExpectedEpoch:  row.Epoch,
		ExpectedTerm:   row.Term,
		ProposerNodeID: row.Primary,
		ProposerBootID: row.PrimaryBootID,
		NodeID:         cl.follower.id,
	})
	if err != nil {
		cl.t.Fatalf("CmdShrinkInSync: %v", err)
	}
	if err := cl.follower.replica.ApplyTable(cl.ctx, tbl); err != nil {
		cl.t.Fatalf("follower ApplyTable: %v", err)
	}
	if err := cl.primary.replica.ApplyTable(cl.ctx, tbl); err != nil {
		cl.t.Fatalf("primary ApplyTable: %v", err)
	}
}

func (cl *livenessCluster) renewLease() {
	sent := cl.primary.replica.OnReportSent()
	cl.primary.replica.OnReportAck(sent, livenessLeaseTTL, cl.clk.NowMS())
}

// catchup runs one catchup on the follower.  it stops the test when the call
// does not return within livenessCallBudget of wall time.
func (cl *livenessCluster) catchup(full bool) error {
	cl.t.Helper()
	ctx, cancel := context.WithTimeout(cl.ctx, livenessCallBudget)
	defer cancel()
	catchupFS := sim.NewSimFS(sim.NewRand(23001))
	errCh := make(chan error, 1)
	go func() {
		if full {
			errCh <- cl.follower.replica.RunFullCatchup(ctx, cl.primary.addr, catchupFS)
			return
		}
		errCh <- cl.follower.replica.RunCatchup(ctx, cl.primary.addr, catchupFS)
	}()
	deadline := time.NewTimer(livenessCallBudget + livenessStallTimeout)
	defer deadline.Stop()
	// Advance SimClock while primary catchup write pacing is active so
	// deterministic clock-based pacing timers fire during synchronous catchup
	// calls (e.g., retry catchup after need_catchup).
	paceTick := time.NewTicker(time.Millisecond)
	defer paceTick.Stop()
	for {
		select {
		case err := <-errCh:
			return err
		case <-paceTick.C:
			if cl.primary != nil && cl.primary.replica.CatchupPacingStats().Active {
				cl.clk.Advance(defaultCatchupPaceInterval)
				cl.renewLease()
			}
		case <-deadline.C:
			cl.t.Fatalf("catchup did not return within %v after its context deadline of %v (writer error %v)",
				livenessStallTimeout, livenessCallBudget, cl.w.firstErr())
			return nil
		}
	}
}

func (cl *livenessCluster) primaryHandler(ctx context.Context, msgID uint8, payload []byte) (uint8, []byte, error) {
	switch msgID {
	case MsgCatchupBlockChunkReq:
		cl.w.onChunk()
	case MsgCatchupDoneReq:
		if req, err := DecodeCatchupDoneReq(payload); err == nil && !req.Abort {
			cl.w.onDone(req.SessionID)
			respID, resp, err := cl.primary.replica.HandleRPC(ctx, msgID, payload)
			if err == nil && respID == MsgCatchupDoneResp {
				if dr, derr := DecodeCatchupDoneResp(resp); derr == nil && !dr.OK {
					cl.mu.Lock()
					cl.doneErr = append(cl.doneErr, dr.ErrMsg)
					cl.mu.Unlock()
				} else if fn := cl.afterDone.Load(); derr == nil && fn != nil {
					(*fn)()
				}
			}
			return respID, resp, err
		}
	case MsgCatchupStartReq:
		req, rerr := DecodeCatchupStartReq(payload)
		respID, resp, err := cl.primary.replica.HandleRPC(ctx, msgID, payload)
		if rerr == nil && err == nil && respID == MsgCatchupStartResp {
			if sr, derr := DecodeCatchupStartResp(resp); derr == nil {
				deltaBytes := 0
				for i := range sr.DeltaRecords {
					deltaBytes += replRecordHeaderBytes + len(sr.DeltaRecords[i].Payload)
				}
				cl.mu.Lock()
				cl.starts = append(cl.starts, livenessStart{
					deltaAttempt: !req.NeedsFullSnapshot && req.LocalLSN > 0 && req.LocalPrefixHash != 0,
					ok:           sr.OK,
					deltaMode:    sr.DeltaMode,
					deltaStream:  sr.DeltaStream,
					deltaBytes:   deltaBytes,
				})
				cl.mu.Unlock()
			}
		}
		return respID, resp, err
	}
	return cl.primary.replica.HandleRPC(ctx, msgID, payload)
}

func (cl *livenessCluster) followerHandler(ctx context.Context, msgID uint8, payload []byte) (uint8, []byte, error) {
	if fn := cl.liveBatchHook.Load(); msgID == MsgCatchupLiveBatch && fn != nil {
		(*fn)()
	}
	return cl.follower.replica.HandleRPC(ctx, msgID, payload)
}

func (cl *livenessCluster) startsSnapshot() []livenessStart {
	cl.mu.Lock()
	defer cl.mu.Unlock()
	return slices.Clone(cl.starts)
}

func (cl *livenessCluster) resetStarts() {
	cl.mu.Lock()
	defer cl.mu.Unlock()
	cl.starts = nil
}

func (cl *livenessCluster) doneErrors() []string {
	cl.mu.Lock()
	defer cl.mu.Unlock()
	return slices.Clone(cl.doneErr)
}

func (cl *livenessCluster) followerInSync() bool {
	row, _ := cl.coord.Table().Shard(1)
	return slices.Contains(row.InSync, cl.follower.id)
}

// followerRecvClosing reports whether the follower has a catchup receiver and
// that receiver refuses live batches.
func (cl *livenessCluster) followerRecvClosing() bool {
	fr := cl.follower.replica
	fr.catchupRecvMu.Lock()
	recv := fr.catchupRecv
	fr.catchupRecvMu.Unlock()
	if recv == nil {
		return false
	}
	recv.mu.Lock()
	defer recv.mu.Unlock()
	return recv.closing
}

// followerRecvRefusingLive reports whether the follower currently refuses
// inbound catchup live batches (either its receiver is closing or has already
// been torn down on abort).
func (cl *livenessCluster) followerRecvRefusingLive() bool {
	fr := cl.follower.replica
	fr.catchupRecvMu.Lock()
	recv := fr.catchupRecv
	fr.catchupRecvMu.Unlock()
	if recv == nil {
		return true
	}
	recv.mu.Lock()
	defer recv.mu.Unlock()
	return recv.closing
}

// waitInSync moves the sim clock in steps of a quarter of
// defaultExpandRetryInterval and writes one record per step.  before each step
// it gives the nodes the same step of wall time.  it returns false when the
// primary reports that the follower needs a new catchup, or when the follower
// is not in InSync after eight expand retry intervals.
func (cl *livenessCluster) waitInSync() bool {
	step := defaultExpandRetryInterval / 4
	bound := 8 * defaultExpandRetryInterval
	for elapsed := time.Duration(0); elapsed <= bound; elapsed += step {
		for deadline := time.Now().Add(step); time.Now().Before(deadline); time.Sleep(time.Millisecond) {
			if cl.followerInSync() {
				return true
			}
			if cl.needCatchup.Load() > 0 {
				return false
			}
		}
		cl.w.writeSmall()
		cl.renewLease()
		cl.clk.Advance(step)
	}
	return cl.followerInSync()
}

// assertParity stops the writer and checks that the follower WAL reaches the
// primary LSN with the same prefix hash.
func (cl *livenessCluster) assertParity() {
	cl.t.Helper()
	cl.w.stopped.Store(true)
	_, pLSN, _, pHash := cl.primary.eng.WALState()
	step := defaultExpandRetryInterval / 4
	for elapsed := time.Duration(0); elapsed <= 8*defaultExpandRetryInterval; elapsed += step {
		for deadline := time.Now().Add(step); time.Now().Before(deadline); time.Sleep(time.Millisecond) {
			if _, fLSN, _, _ := cl.follower.eng.WALState(); fLSN >= pLSN {
				break
			}
		}
		if _, fLSN, _, _ := cl.follower.eng.WALState(); fLSN >= pLSN {
			break
		}
		cl.renewLease()
		cl.clk.Advance(step)
	}
	_, fLSN, _, fHash := cl.follower.eng.WALState()
	if fLSN != pLSN || fHash != pHash {
		cl.t.Fatalf("follower WAL (lsn %d, hash 0x%x) does not match primary WAL (lsn %d, hash 0x%x)", fLSN, fHash, pLSN, pHash)
	}
}

// primaryWALBytesAfter returns the replicated size of the primary WAL records
// for the shard with an LSN above lsn.  this is the size that a delta catchup
// from lsn sends.
func (cl *livenessCluster) primaryWALBytesAfter(lsn uint64) int {
	cl.t.Helper()
	total := 0
	err := cl.primary.walCoord.WAL().ReplayShardRange(1, lsn+1, 0, func(rec wal.Record) error {
		total += replRecordHeaderBytes + len(rec.Payload)
		return nil
	})
	if err != nil {
		cl.t.Fatalf("replay primary WAL: %v", err)
	}
	return total
}

// livenessWriter writes on the primary at a rate set by the progress of the
// follower.  each write waits until every running primary live stream has
// read all but half a live buffer of records, so the healthy path never
// overflows a live subscriber.
type livenessWriter struct {
	cl        *livenessCluster
	mu        sync.Mutex
	nextID    uint64
	largeSize int
	stopped   atomic.Bool
	// noWait makes writes skip waitStreamDelivery.
	noWait atomic.Bool

	// replaying is true between replica.catchup.before_replay_live and
	// CatchupDone.  only then does each follower apply step cause writes.
	replaying atomic.Bool
	applied   atomic.Int64
	// applyPerWrite is the number of records the follower applies for each
	// write.  a value above the records per write makes the backlog shrink
	// on each replay pass.
	applyPerWrite int64
	// backlog is the number of small writes at replica.catchup.before_install.
	backlog int
	// largeOnApply makes each apply step write one large record and delete it.
	largeOnApply bool
	// replayStartLSN is the primary Tail head when the follower starts to
	// replay.
	replayStartLSN atomic.Uint64
	// allowedOverflows is the number of Tail subscriber overflows that the
	// invariant check accepts.
	allowedOverflows uint64

	writes       atomic.Int64
	closedWrites atomic.Int64
	err          atomic.Value
	violation    atomic.Value
}

type livenessErr struct {
	err error
}

func (w *livenessWriter) fail(err error) {
	w.err.CompareAndSwap(nil, livenessErr{err: err})
}

func (w *livenessWriter) firstErr() error {
	if v := w.err.Load(); v != nil {
		return v.(livenessErr).err
	}
	return nil
}

func (w *livenessWriter) firstViolation() string {
	if v := w.violation.Load(); v != nil {
		return v.(string)
	}
	return ""
}

func (w *livenessWriter) writeSmall() {
	w.write(false)
}

func (w *livenessWriter) write(large bool) {
	if w.stopped.Load() || w.firstErr() != nil {
		return
	}
	w.mu.Lock()
	defer w.mu.Unlock()
	closing := w.cl.followerRecvClosing()
	w.nextID++
	id := livenessRunID(w.nextID)
	ev := []byte(fmt.Sprintf(`{"name":"ev","data":{"n":%d}}`, w.nextID))
	if large {
		ev = make([]byte, w.largeSize)
		copy(ev, fmt.Sprintf(`{"name":"ev","data":{"n":%d}}`, w.nextID))
	}
	ctx, cancel := context.WithTimeout(w.cl.ctx, livenessStallTimeout)
	defer cancel()
	eng := w.cl.primary.eng
	if _, err := eng.CreateRecord(ctx, record.CreateRecordReq{
		ID:     id,
		Meta:   record.RecordMeta{ID: id},
		Events: [][]byte{ev},
	}); err != nil {
		w.fail(fmt.Errorf("create run %d: %w", w.nextID, err))
		return
	}
	if large {
		if err := eng.DeleteRecord(ctx, record.DeleteRecordReq{ID: id}); err != nil {
			w.fail(fmt.Errorf("delete run %d: %w", w.nextID, err))
			return
		}
	}
	w.writes.Add(1)
	if closing {
		w.closedWrites.Add(1)
	}
	if v := liveSubscriberViolation(w.cl.primary.replica, w.allowedOverflows); v != "" {
		w.violation.CompareAndSwap(nil, v)
	}
	if !w.noWait.Load() {
		w.waitStreamDelivery()
	}
}

// waitStreamDelivery returns when no running live stream on the primary has
// more than half a live buffer of records in its subscriber channel.  the
// writer waits so that the throughput of the live stream does not limit the
// tests.  TestCatchupLivenessLiveOverflowFailsSession covers a subscriber
// that overflows because its live stream does not read.  a subscriber whose
// live stream exited does not make the writer wait, so a subscriber that
// nothing reads still fills and overflows.
func (w *livenessWriter) waitStreamDelivery() {
	r := w.cl.primary.replica
	slack := livenessLiveBuf / 2
	deadline := time.Now().Add(livenessStallTimeout)
	for {
		r.catchupMu.Lock()
		var running []uint64
		for _, s := range r.catchupSessions {
			select {
			case <-s.streamDone:
			default:
				running = append(running, s.subID)
			}
		}
		r.catchupMu.Unlock()
		busy := false
		r.tail.mu.Lock()
		for _, id := range running {
			if sub, ok := r.tail.subscribers[id]; ok && !sub.closed && len(sub.ch) > slack {
				busy = true
			}
		}
		r.tail.mu.Unlock()
		if !busy {
			return
		}
		if time.Now().After(deadline) {
			w.fail(fmt.Errorf("a running primary live stream did not read its subscriber channel within %v", livenessStallTimeout))
			return
		}
		time.Sleep(20 * time.Microsecond)
	}
}

func (w *livenessWriter) onChunk() {
	w.writeSmall()
}

func (w *livenessWriter) onDone(sessionID uint64) {
	w.replaying.Store(false)
	// the first write makes the primary send a live batch.  the follower
	// answers it with catchupClosingReason and the primary live stream exits.
	w.writeSmall()
	r := w.cl.primary.replica
	r.catchupMu.Lock()
	sess := r.catchupSessions[sessionID]
	r.catchupMu.Unlock()
	if sess != nil {
		select {
		case <-sess.streamDone:
		case <-time.After(livenessStallTimeout):
			w.fail(fmt.Errorf("primary live stream of session %d did not exit after the follower closed the live stream", sessionID))
			return
		}
	}
	// these writes go to the Tail with no live stream to read them.  a
	// subscriber that stays registered overflows and CatchupDone fails.
	for range 2 * livenessLiveBuf {
		w.writeSmall()
	}
}

func (w *livenessWriter) hook(point string) {
	switch point {
	case "replica.catchup.before_install":
		for range w.backlog {
			w.writeSmall()
		}
	case "replica.catchup.before_replay_live":
		w.replayStartLSN.Store(w.cl.primary.replica.Tail().MaxLSN())
		w.replaying.Store(true)
	case "engine.apply.after_record":
		if !w.replaying.Load() {
			return
		}
		if w.applied.Add(1)%w.applyPerWrite == 0 {
			w.write(w.largeOnApply)
		}
	}
}

func livenessRunID(n uint64) ulid.ULID {
	var id ulid.ULID
	for i := range 8 {
		id[i] = byte(n >> (56 - 8*i))
	}
	return id
}

// liveSubscriberViolation returns a description of the first primary Tail
// subscriber that nothing reads, or "" when there is none.  a live catchup
// subscriber must be read by its live stream or belong to a session that is
// closing.  a subscriber with no reader fills, overflows, and makes
// CatchupDone fail with ErrCatchupStalled.  more than allowedOverflows Tail
// subscriber overflows is also a violation.
func liveSubscriberViolation(r *Replica, allowedOverflows uint64) string {
	r.catchupMu.Lock()
	sessions := make([]*primaryCatchupSession, 0, len(r.catchupSessions))
	for _, s := range r.catchupSessions {
		sessions = append(sessions, s)
	}
	r.catchupMu.Unlock()

	// read the live stream state before the Tail state.  a live stream that
	// removes its subscriber does so before it exits, so this order gives no
	// false report.
	var exited []*primaryCatchupSession
	for _, s := range sessions {
		select {
		case <-s.streamDone:
		default:
			continue
		}
		if closing, _ := s.isAborted(); closing {
			continue
		}
		exited = append(exited, s)
	}
	r.tail.mu.Lock()
	defer r.tail.mu.Unlock()
	for _, s := range exited {
		if _, ok := r.tail.subscribers[s.subID]; ok {
			return fmt.Sprintf("tail subscriber %d of catchup session %d is registered but its live stream exited", s.subID, s.sessionID)
		}
	}
	if n := r.tail.overflowedSubscribers; n > allowedOverflows {
		return fmt.Sprintf("tail overflowed %d catchup subscriber(s), want at most %d", n, allowedOverflows)
	}
	return ""
}

func seedColdRuns(t *testing.T, cl *livenessCluster, n int) {
	t.Helper()
	for i := range n {
		cl.w.writeSmall()
		if err := cl.w.firstErr(); err != nil {
			t.Fatalf("seed write %d: %v", i, err)
		}
		if err := cl.primary.eng.FlushRun(livenessRunID(cl.w.nextID)); err != nil {
			t.Fatalf("FlushRun %d: %v", i, err)
		}
	}
}

func catchupFailures(t *testing.T, role, reason string) int64 {
	t.Helper()
	v, _ := clusterMetricValue(t, "inngest_statestore_catchup_failures_total", map[string]string{
		"shard_kind": "run",
		"kind":       "full",
		"role":       role,
		"reason":     reason,
	})
	return v
}

// TestCatchupLivenessSteadyWriterOneSession runs one full catchup while the
// primary writes through every phase.  the writes after the follower closes
// the live stream are more than CatchupLiveBufSize and the replayed backlog
// is many times TailMaxRecords.  the catchup must finish in one session with
// no Tail subscriber left unread, no NeedCatchup, and a follower WAL equal to
// the primary WAL.
func TestCatchupLivenessSteadyWriterOneSession(t *testing.T) {
	cl := newLivenessCluster(t, true)
	cl.w.applyPerWrite = 2
	cl.w.backlog = 10 * livenessTailRecords
	seedColdRuns(t, cl, 6)

	sim.SetPointHook(cl.w.hook)
	defer sim.SetPointHook(nil)

	before := cl.w.writes.Load()
	err := cl.catchup(true)
	if v := cl.w.firstViolation(); v != "" {
		t.Errorf("live subscriber invariant: %s", v)
	}
	if err != nil {
		t.Fatalf("RunFullCatchup: %v (CatchupDone errors %v)", err, cl.doneErrors())
	}
	if err := cl.w.firstErr(); err != nil {
		t.Fatalf("writer: %v", err)
	}
	stats := cl.primary.replica.Tail().Stats()
	t.Logf("catchup writes %d (after close %d) applied %d tail %+v", cl.w.writes.Load()-before, cl.w.closedWrites.Load(), cl.w.applied.Load(), stats)
	if got := cl.w.writes.Load() - before; got < int64(cl.w.backlog) {
		t.Fatalf("writer made %d writes during catchup, want at least %d", got, cl.w.backlog)
	}
	if got := cl.w.closedWrites.Load(); got <= livenessLiveBuf {
		t.Fatalf("writer made %d writes after the follower closed the live stream, want more than CatchupLiveBufSize %d", got, livenessLiveBuf)
	}
	if start := cl.w.replayStartLSN.Load(); stats.EvictedRecords == 0 || stats.MinLSN <= start+1 {
		t.Fatalf("tail evicted %d records and starts at lsn %d, want the record after replay start lsn %d evicted", stats.EvictedRecords, stats.MinLSN, start)
	}
	if !cl.waitInSync() {
		t.Fatalf("follower not in InSync within %v of sim time (NeedCatchup reports %d)", 8*defaultExpandRetryInterval, cl.needCatchup.Load())
	}
	if n := cl.needCatchup.Load(); n != 0 {
		t.Fatalf("primary reported NeedCatchup %d time(s) after CatchupDone", n)
	}
	if starts := cl.startsSnapshot(); len(starts) != 1 {
		t.Fatalf("catchup used %d sessions, want 1", len(starts))
	}
	if v := cl.w.firstViolation(); v != "" {
		t.Fatalf("live subscriber invariant: %s", v)
	}
	cl.assertParity()
}

// staleCatchupResult is the outcome of runStaleCatchup.
type staleCatchupResult struct {
	converged bool
	starts    []livenessStart
	gapBytes  int
}

// runStaleCatchup makes the follower stale by more than maxCatchupInlineDeltaBytes
// and then runs catchup sessions until the follower is in InSync or
// maxSessions sessions ran.  during each replay the primary writes one large
// record and its delete for each applyPerWrite records that the follower
// applies.
func runStaleCatchup(t *testing.T, largeSize int, applyPerWrite int64, backlog int, maxSessions int, legacy bool) staleCatchupResult {
	t.Helper()
	cl := newLivenessCluster(t, true)
	if legacy {
		cl.mt.Register(cl.primary.addr, func(ctx context.Context, id uint8, data []byte) (uint8, []byte, error) {
			if id == MsgCatchupStartReq {
				req, err := DecodeCatchupStartReq(data)
				if err != nil {
					return 0, nil, err
				}
				req.SupportsDeltaStream = false
				data = EncodeCatchupStartReq(req)
			}
			return cl.primaryHandler(ctx, id, data)
		})
	}
	cl.w.largeSize = largeSize
	seedColdRuns(t, cl, 4)
	if err := cl.catchup(true); err != nil {
		t.Fatalf("initial RunFullCatchup: %v", err)
	}
	if !cl.waitInSync() {
		t.Fatal("follower not in InSync after the initial catchup")
	}

	// make the follower stale.  it leaves InSync and gets no records while
	// the primary writes more than the delta cap.
	cl.shrinkFollower()
	cl.mt.Partition(cl.primary.addr, cl.follower.addr)
	for i := range maxCatchupInlineDeltaBytes/largeSize + 16 {
		cl.w.write(true)
		if err := cl.w.firstErr(); err != nil {
			t.Fatalf("gap write %d: %v", i, err)
		}
	}
	cl.mt.Heal(cl.primary.addr, cl.follower.addr)
	_, fLSN, _, _ := cl.follower.eng.WALState()
	res := staleCatchupResult{
		gapBytes: cl.primaryWALBytesAfter(fLSN),
	}

	cl.w.applyPerWrite = applyPerWrite
	cl.w.largeOnApply = true
	cl.w.backlog = backlog
	cl.resetStarts()
	sim.SetPointHook(cl.w.hook)
	defer sim.SetPointHook(nil)

	for session := 0; session < maxSessions && !res.converged; session++ {
		cl.needCatchup.Store(0)
		if err := cl.catchup(false); err != nil {
			t.Logf("catchup session %d: %v", session, err)
			continue
		}
		if err := cl.w.firstErr(); err != nil {
			t.Fatalf("writer: %v", err)
		}
		res.converged = cl.waitInSync()
	}
	res.starts = cl.startsSnapshot()
	_, pLSN, _, _ := cl.primary.eng.WALState()
	t.Logf("gap %d bytes, starts %+v, writes %d, applied %d, primary lsn %d, tail %+v",
		res.gapBytes, res.starts, cl.w.writes.Load(), cl.w.applied.Load(), pLSN, cl.primary.replica.Tail().Stats())
	for i, s := range res.starts {
		if s.deltaBytes > maxCatchupInlineDeltaBytes {
			t.Fatalf("catchup start %d sent a delta of %d bytes, above maxCatchupInlineDeltaBytes %d", i, s.deltaBytes, maxCatchupInlineDeltaBytes)
		}
	}
	if v := cl.w.firstViolation(); v != "" {
		t.Fatalf("live subscriber invariant: %s", v)
	}
	if res.converged {
		cl.assertParity()
	}
	return res
}

func TestCatchupLivenessStreamAboveInlineCap(t *testing.T) {
	res := runStaleCatchup(t, livenessLargeRecord, 4, 4*(maxCatchupInlineDeltaBytes/livenessLargeRecord+16), 1, false)
	if res.gapBytes <= maxCatchupInlineDeltaBytes || !res.converged || len(res.starts) != 1 ||
		!res.starts[0].deltaStream || !res.starts[0].deltaMode || res.starts[0].deltaBytes != 0 {
		t.Fatalf("expected one streamed delta with no inline records, got %+v", res)
	}
}

// TestCatchupLivenessGapAboveDeltaCapConverges checks a peer without
// streaming support.  closing the live stream too early forces a second
// full snapshot after the tail drops the writes made during replay.
func TestCatchupLivenessGapAboveDeltaCapConverges(t *testing.T) {
	const maxFullSnapshots = 1
	res := runStaleCatchup(t, livenessLargeRecord, 4, 4*(maxCatchupInlineDeltaBytes/livenessLargeRecord+16), maxFullSnapshots+1, true)
	if res.gapBytes <= maxCatchupInlineDeltaBytes {
		t.Fatalf("gap of %d bytes is not above maxCatchupInlineDeltaBytes %d", res.gapBytes, maxCatchupInlineDeltaBytes)
	}
	if len(res.starts) == 0 || !res.starts[0].deltaAttempt || !res.starts[0].ok || res.starts[0].deltaMode {
		t.Fatalf("first catchup start %+v, want a delta attempt that the primary answers with a full snapshot", res.starts)
	}
	full := 0
	for _, s := range res.starts {
		if s.ok && !s.deltaMode {
			full++
		}
	}
	if full > maxFullSnapshots {
		t.Fatalf("catchup used %d full snapshots, want at most %d (starts %+v)", full, maxFullSnapshots, res.starts)
	}
	if !res.converged {
		t.Fatalf("follower not in InSync after %d catchup sessions (starts %+v)", len(res.starts), res.starts)
	}
}

// TestCatchupLivenessReplayPaceAboveHalf writes one 1 MiB record and its
// delete (2 WAL records) for each three records that the follower replays, so
// each replay pass shrinks the backlog by one third only. With write pacing
// (revised), live replay keeps Stream 0 open until the primary measures
// (head - applied) <= CloseAt, so the follower converges to InSync with a
// single full snapshot.
func TestCatchupLivenessReplayPaceAboveHalf(t *testing.T) {
	if raceEnabled {
		t.Skip("the race detector slows the follower replay past its wall-clock deadline")
	}
	const (
		maxSessions      = 4
		maxFullSnapshots = 1
	)
	res := runStaleCatchup(t, 1<<20, 3, 10*livenessTailRecords, maxSessions, true)
	full := 0
	for _, s := range res.starts {
		if s.ok && !s.deltaMode {
			full++
		}
	}
	if !res.converged || full > maxFullSnapshots {
		t.Fatalf("follower in InSync %v after %d sessions with %d full snapshots, want InSync with at most %d (starts %+v)",
			res.converged, len(res.starts), full, maxFullSnapshots, res.starts)
	}
}

// TestCatchupLivenessLiveOverflowFailsSession makes the subscriber of the
// first catchup session overflow while the live stream is open.  the live
// stream waits in a live batch call during the overflow and gets the closing
// answer, so only CatchupDone can see the overflow.  CatchupDone must fail
// the session because the follower catchup WAL has no copy of the records
// that the subscriber dropped.  the next catchup must converge.
func TestCatchupLivenessLiveOverflowFailsSession(t *testing.T) {
	cl := newLivenessCluster(t, true)
	cl.w.applyPerWrite = 2
	cl.w.allowedOverflows = 1
	seedColdRuns(t, cl, 6)

	// the first live batch on the follower waits until the follower refuses
	// live batches.  the primary live stream then gets the closing answer
	// and exits without reading its closed subscriber channel.
	var (
		blockOnce sync.Once
		blocked   = make(chan struct{})
	)
	blockFirst := func() {
		first := false
		blockOnce.Do(func() { first = true })
		if !first {
			return
		}
		close(blocked)
		for deadline := time.Now().Add(livenessCallBudget); !cl.followerRecvRefusingLive(); time.Sleep(50 * time.Microsecond) {
			if time.Now().After(deadline) {
				cl.w.fail(errors.New("follower did not refuse live batches within the catchup call budget"))
				return
			}
		}
	}
	cl.liveBatchHook.Store(&blockFirst)
	var burstDone atomic.Bool
	sim.SetPointHook(func(point string) {
		if point == "replica.catchup.before_install" && burstDone.CompareAndSwap(false, true) {
			cl.w.writeSmall()
			select {
			case <-blocked:
			case <-time.After(livenessStallTimeout):
				cl.w.fail(errors.New("primary did not send a live batch within the stall timeout"))
				return
			}
			cl.w.noWait.Store(true)
			for range 2 * livenessLiveBuf {
				cl.w.writeSmall()
			}
			cl.w.noWait.Store(false)
		}
		cl.w.hook(point)
	})
	defer sim.SetPointHook(nil)

	primaryBefore := catchupFailures(t, catchupRolePrimary, catchupFailTailOverflow)
	followerBefore := catchupFailures(t, catchupRoleFollower, catchupFailTailOverflow)
	err := cl.catchup(true)
	if werr := cl.w.firstErr(); werr != nil {
		t.Fatalf("writer: %v", werr)
	}
	if got := cl.primary.replica.Tail().OverflowedSubscribers(); got != 1 {
		t.Fatalf("tail overflowed %d subscribers, want 1", got)
	}
	if err == nil {
		t.Fatal("first catchup succeeded after its Tail subscriber overflowed, want CatchupDone to fail the session")
	}
	if !errors.Is(err, ErrCatchupAborted) || !strings.Contains(err.Error(), ErrCatchupStalled.Error()) {
		t.Fatalf("first catchup error %v, want %v from CatchupDone", err, ErrCatchupStalled)
	}
	if got := catchupFailures(t, catchupRolePrimary, catchupFailTailOverflow) - primaryBefore; got != 1 {
		t.Fatalf("primary catchup_failures_total reason %s grew by %d, want 1", catchupFailTailOverflow, got)
	}
	followerGrowth := catchupFailures(t, catchupRoleFollower, catchupFailTailOverflow) - followerBefore
	if *flagCatchupKnown && followerGrowth != 1 {
		// KNOWN LIMITATION: the follower labels a CatchupDone overflow
		// failure as stall_timeout or aborted, never as tail_overflow.
		t.Errorf("follower catchup_failures_total reason %s grew by %d, want 1", catchupFailTailOverflow, followerGrowth)
	}

	cl.liveBatchHook.Store(nil)
	cl.needCatchup.Store(0)
	if err := cl.catchup(false); err != nil {
		t.Fatalf("second catchup: %v (CatchupDone errors %v)", err, cl.doneErrors())
	}
	if err := cl.w.firstErr(); err != nil {
		t.Fatalf("writer: %v", err)
	}
	if !cl.waitInSync() {
		t.Fatalf("follower not in InSync within %v of sim time after the second catchup (NeedCatchup reports %d)", 8*defaultExpandRetryInterval, cl.needCatchup.Load())
	}
	if v := cl.w.firstViolation(); v != "" {
		t.Fatalf("live subscriber invariant: %s", v)
	}
	cl.assertParity()
}

// TestCatchupLivenessTailEvictedFollowerRecovers partitions the follower
// right after a CatchupDone that succeeded, before the follower is in
// Expanding.  writes on the primary do not wait for the follower, and the
// primary writes past TailMaxRecords, so the next record of the follower is
// no longer in the Tail.  the cluster is made like Node makes it, with no
// OnPeerNeedCatchup callback.  a loop like the catchup loop of Node starts a
// catchup when the follower needs catchup, or when the follower is not in
// InSync or Expanding and the table epoch is not the epoch of its last
// catchup.  these are the two conditions of Node.maybeStartCatchup.  the
// loop does not run the follower stall check of Node, so only the batch with
// the LSN gap from the primary can start the catchup.  the follower must be
// in InSync with all records from before the heal within
// DefaultSlowFollowerDuration and eight expand retry intervals of sim time,
// and its WAL must then match the primary WAL.
func TestCatchupLivenessTailEvictedFollowerRecovers(t *testing.T) {
	cl := newLivenessCluster(t, false)
	seedColdRuns(t, cl, 4)
	var partitionOnce sync.Once
	partition := func() {
		partitionOnce.Do(func() { cl.mt.Partition(cl.primary.addr, cl.follower.addr) })
	}
	cl.afterDone.Store(&partition)
	if err := cl.catchup(true); err != nil {
		t.Fatalf("initial RunFullCatchup: %v", err)
	}
	cl.afterDone.Store(nil)
	row, _ := cl.coord.Table().Shard(1)
	doneEpoch := row.Epoch
	_, joinedLSN, _, _ := cl.follower.eng.WALState()

	for i := range 2 * livenessTailRecords {
		cl.w.writeSmall()
		if err := cl.w.firstErr(); err != nil {
			t.Fatalf("write %d while the follower is partitioned: %v", i, err)
		}
	}
	_, healLSN, _, _ := cl.primary.eng.WALState()
	if min := cl.primary.replica.Tail().MinLSN(); min <= joinedLSN+1 {
		t.Fatalf("tail starts at lsn %d, want the follower next lsn %d evicted", min, joinedLSN+1)
	}
	cl.mt.Heal(cl.primary.addr, cl.follower.addr)

	step := defaultExpandRetryInterval / 4
	bound := DefaultSlowFollowerDuration + 8*defaultExpandRetryInterval
	sessions := 0
	for elapsed := time.Duration(0); elapsed <= bound; elapsed += step {
		_, fLSN, _, _ := cl.follower.eng.WALState()
		if cl.followerInSync() && fLSN >= healLSN {
			t.Logf("follower recovered after %v of sim time and %d catchup sessions", elapsed, sessions)
			cl.assertParity()
			return
		}
		row, _ := cl.coord.Table().Shard(1)
		inQuorum := slices.Contains(row.InSync, cl.follower.id) || slices.Contains(row.Expanding, cl.follower.id)
		if cl.follower.replica.NeedsCatchup() || (!inQuorum && row.Epoch != doneEpoch) {
			sessions++
			if err := cl.catchup(false); err != nil {
				t.Logf("catchup session %d: %v", sessions, err)
			} else {
				row, _ := cl.coord.Table().Shard(1)
				doneEpoch = row.Epoch
			}
		}
		cl.w.writeSmall()
		if err := cl.w.firstErr(); err != nil {
			t.Fatalf("writer: %v", err)
		}
		cl.renewLease()
		cl.clk.Advance(step)
		for deadline := time.Now().Add(step); time.Now().Before(deadline); time.Sleep(time.Millisecond) {
			if _, fLSN, _, _ := cl.follower.eng.WALState(); cl.followerInSync() && fLSN >= healLSN {
				break
			}
		}
	}
	row, _ = cl.coord.Table().Shard(1)
	_, fLSN, _, _ := cl.follower.eng.WALState()
	t.Fatalf("follower not recovered within %v of sim time: follower lsn %d, heal lsn %d, InSync %v, Expanding %v, follower NeedsCatchup %v, catchup sessions %d",
		bound, fLSN, healLSN, row.InSync, row.Expanding, cl.follower.replica.NeedsCatchup(), sessions)
}
