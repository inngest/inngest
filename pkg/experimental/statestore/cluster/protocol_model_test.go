package cluster_test

import (
	"context"
	"fmt"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/inngest/inngest/pkg/experimental/statestore/cluster"
	"github.com/inngest/inngest/pkg/experimental/statestore/sim"
	"github.com/stretchr/testify/require"
)

// modelLogRec mirrors a single replicated WAL record (Term, LSN, IsBarrier).
type modelLogRec struct {
	term      uint64
	lsn       uint64
	isBarrier bool
}

// modelReplicaState captures one replica's durable NVMe log, asynchronous
// local routing table view (nodeTableEpoch, nodeTerm, nodePrimary,
// appliedInSync, appliedExpanding), promotion/serving/recovering/transfer
// flags, discrete monotonic lease expiry and WaitLeaseBeforeOpen deadline,
// partition status, and the last report visible to the controller (which may
// lag behind local crashes until RegisterNode / SendReport fires).
type modelReplicaState struct {
	durable      []modelLogRec
	reportedTerm uint64
	reportedLSN  uint64
	reportedBoot string
	// reportedOpenTerm is the term of the last report that said open
	// primary, or 0.  reportedRecovering is the last report that said
	// ModeRecovering.  Controller.PlanElect reads no other part of the role,
	// because the unhealthy-primary timers in this model have expired.
	reportedOpenTerm   uint64
	reportedRecovering bool
	nodeTableEpoch     uint64
	nodeTerm           uint64
	nodePrimary        string
	appliedInSync      []string
	appliedExpanding   []string
	serving            bool
	promoting          bool
	recovering         bool
	plannedTransfer    bool
	transferTarget     string
	localLeaseExpiry   int
	openNotBefore      int
	partitioned        bool
	// acked is the log length that each peer acknowledged to this node while
	// it is primary.  it resets when the node leaves the primary role, because
	// production stops the Replicator that keeps the acks.
	acked [3]uint8
	// commitLSN is the commit point of the engine of this node.  a follower
	// takes the lower of the commit point that its primary sends and the
	// length of its own log.
	commitLSN uint8
	// beginReady and finishReady are bit masks of peers whose ack reached the
	// CmdBeginExpand or CmdExpandInSync threshold.  the Replicator fires the
	// expand callback at ack time, so a later write does not cancel the
	// proposal.
	beginReady  uint8
	finishReady uint8
}

func (r modelReplicaState) clone() modelReplicaState {
	r.durable = slices.Clone(r.durable)
	r.appliedInSync = slices.Clone(r.appliedInSync)
	r.appliedExpanding = slices.Clone(r.appliedExpanding)
	return r
}

// resetPrimarySession clears the acks and expand masks.  production keeps
// them in the Replicator, which stops when the node stops being primary.
func (r *modelReplicaState) resetPrimarySession() {
	r.acked = [3]uint8{}
	r.beginReady = 0
	r.finishReady = 0
}

// isModePrimary reports whether the replica is in ModePrimary.  the lease can
// be expired, which closes the replica but keeps its mode.
func (r modelReplicaState) isModePrimary(nid string) bool {
	return r.nodePrimary == nid && !r.promoting && !r.recovering && !r.plannedTransfer
}

// isStreaming reports whether the Replicator of this replica sends batches.
// a promoting primary starts its Replicator only after its term barrier is in
// its WAL, so a peer that accepts the batch also learns the new term.
func (r modelReplicaState) isStreaming(now int) bool {
	if r.serving {
		return now < r.localLeaseExpiry
	}
	return r.promoting && logLastTerm(r.durable) >= r.nodeTerm
}

// reportOpenTerm returns the reportedOpenTerm value that the next report of
// this replica carries.  the report reflects the state before the reply.
func (r modelReplicaState) reportOpenTerm() uint64 {
	if r.serving {
		return r.nodeTerm
	}
	return 0
}

func logLastTerm(log []modelLogRec) uint64 {
	if len(log) == 0 {
		return 0
	}
	return log[len(log)-1].term
}

func logLastLSN(log []modelLogRec) uint64 {
	if len(log) == 0 {
		return 0
	}
	return log[len(log)-1].lsn
}

func logHasRec(log []modelLogRec, target modelLogRec) bool {
	return slices.Contains(log, target)
}

func dataRecordCount(log []modelLogRec) uint64 {
	var count uint64
	for _, rec := range log {
		if !rec.isBarrier {
			count++
		}
	}
	return count
}

func matchingPrefixLen(a, b []modelLogRec) int {
	n := min(len(a), len(b))
	k := 0
	for k < n && a[k] == b[k] {
		k++
	}
	return k
}

// committedPrefixLen returns how many leading records of log are committed.
// for a primary in ModePrimary this equals the Replicator commit point,
// because ConfirmTermBarrier commits the whole log of the new primary.
func committedPrefixLen(log, committed []modelLogRec) int {
	k := 0
	for k < len(log) && logHasRec(committed, log[k]) {
		k++
	}
	return k
}

func termBarrierIdx(log []modelLogRec, term uint64) int {
	for i, rec := range log {
		if rec.term == term && rec.isBarrier {
			return i
		}
	}
	return -1
}

func isLogPrefix(prefix, full []modelLogRec) bool {
	if len(prefix) > len(full) {
		return false
	}
	for i := range prefix {
		if prefix[i] != full[i] {
			return false
		}
	}
	return true
}

// modelTransferCmd is a CmdTransferPrimary in flight to the table.  the
// network can delay it, so it can apply after its proposer stopped waiting
// for it and restored itself.
type modelTransferCmd struct {
	has      bool
	from     int
	to       string
	epoch    uint64
	term     uint64
	fromBoot string
	toBoot   string
}

// protocolModelState is one concrete node in the BFS state graph driven
// directly through the production cluster.Table.Apply and
// cluster.Controller.PlanElect state machines.
type protocolModelState struct {
	tbl           *cluster.Table
	now           int
	replicas      [3]modelReplicaState
	boots         [3]int    // local process boot generation (may exceed Table.Nodes[n].BootID between Crash and RegisterNode)
	expandingBoot [3]string // CandidateBootID bound at CmdBeginExpand (matches Replicator peer boot tracking)
	transferCmd   modelTransferCmd
	committed     []modelLogRec
	trace         *modelTraceStore
	id            int32
	parentID      int32
	step          string
	depth         int
	// tags names coverage cases of the step that created this state.  the
	// checker counts them and then clears the field.
	tags []string
}

// modelTraceStore keeps the step and parent of every visited state.  the
// queue then keeps only the states it still has to expand.
type modelTraceStore struct {
	parents []int32
	steps   []string
}

func (st *modelTraceStore) add(parentID int32, step string) int32 {
	st.parents = append(st.parents, parentID)
	st.steps = append(st.steps, step)
	return int32(len(st.steps) - 1)
}

var modelNodeIDs = [3]string{"n1", "n2", "n3"}

func modelNodeIdx(id string) int {
	for i, nid := range modelNodeIDs {
		if nid == id {
			return i
		}
	}
	return -1
}

func modelBootID(idx, gen int) string {
	return fmt.Sprintf("b%d-%d", idx+1, gen)
}

func parseModelBootGen(bootID string) uint8 {
	if len(bootID) >= 4 && bootID[0] == 'b' && bootID[2] == '-' {
		return uint8(bootID[3] - '0')
	}
	return 0
}

func (s *protocolModelState) localBootID(idx int) string {
	return modelBootID(idx, s.boots[idx])
}

func (s *protocolModelState) isPrimaryLocalBootCurrent(sr cluster.ShardRow, idx int) bool {
	return idx >= 0 && sr.Primary == modelNodeIDs[idx] && sr.PrimaryBootID == s.localBootID(idx) && s.tbl.IsPrimaryBootCurrent(sr.ShardID)
}

func (s *protocolModelState) clone(step string) *protocolModelState {
	// cluster.Table is immutable (Table.Apply always returns a new copy), so
	// states that do not mutate the routing table can share the pointer safely.
	next := &protocolModelState{
		tbl:           s.tbl,
		now:           s.now,
		boots:         s.boots,
		expandingBoot: s.expandingBoot,
		transferCmd:   s.transferCmd,
		committed:     slices.Clone(s.committed),
		trace:         s.trace,
		id:            -1,
		parentID:      s.id,
		step:          step,
		depth:         s.depth + 1,
	}
	for i := range s.replicas {
		next.replicas[i] = s.replicas[i].clone()
	}
	return next
}

func (s *protocolModelState) traceString() string {
	steps := make([]string, 0, s.depth+1)
	steps = append(steps, s.step)
	for id := s.parentID; id >= 0; id = s.trace.parents[id] {
		steps = append(steps, s.trace.steps[id])
	}
	slices.Reverse(steps)
	return strings.Join(steps, "\n  ")
}

func (s *protocolModelState) countPartitioned(numNodes int) int {
	n := 0
	for i := range numNodes {
		if s.replicas[i].partitioned {
			n++
		}
	}
	return n
}

func (s *protocolModelState) countRebooted(numNodes int) int {
	n := 0
	for i := range numNodes {
		if s.boots[i] > 1 {
			n++
		}
	}
	return n
}

// noteAck records that peer j acknowledged its whole log to primary i.  the
// follower acks only a log that is a prefix of the primary log.
func (s *protocolModelState) noteAck(i, j int) {
	p := &s.replicas[i]
	if ack := uint8(len(s.replicas[j].durable)); ack > p.acked[j] {
		p.acked[j] = ack
	}
	s.refreshExpandReady(i, j)
}

// refreshExpandReady applies the Replicator.checkExpandLocked thresholds to
// the recorded ack of peer j.  a peer outside the quorum view is ready to
// begin at the commit point, and a peer in appliedExpanding is ready to
// finish at the head.
func (s *protocolModelState) refreshExpandReady(i, j int) {
	p := &s.replicas[i]
	fid := modelNodeIDs[j]
	bit := uint8(1) << uint(j)
	inISR := slices.Contains(p.appliedInSync, fid)
	inExp := slices.Contains(p.appliedExpanding, fid)
	if !inExp {
		p.finishReady &^= bit
	}
	if inISR || inExp {
		p.beginReady &^= bit
	}
	ack := int(p.acked[j])
	if ack == 0 || inISR {
		return
	}
	commit := committedPrefixLen(p.durable, s.committed)
	if inExp {
		if ack >= len(p.durable) && ack >= commit {
			p.finishReady |= bit
		}
		return
	}
	if ack >= commit {
		p.beginReady |= bit
	}
}

func (s *protocolModelState) refreshAllExpandReady(i, numNodes int) {
	for j := range numNodes {
		if j != i {
			s.refreshExpandReady(i, j)
		}
	}
}

// quorumAcked reports whether every member of the quorum view of primary i
// acknowledged at least n records.  this is the CommitLevelAll rule of
// Replicator.recomputeCommittedLocked over InSync and Expanding.
func (s *protocolModelState) quorumAcked(i, n int) bool {
	p := s.replicas[i]
	if len(p.appliedInSync) == 0 {
		return false
	}
	for _, view := range [][]string{p.appliedInSync, p.appliedExpanding} {
		for _, mid := range view {
			m := modelNodeIdx(mid)
			if m == i {
				continue
			}
			if int(p.acked[m]) < n {
				return false
			}
		}
	}
	return true
}

// modelElectCoord gives Controller.PlanElect a coordinator with no leader
// grace window.  PlanElect reads no other Coordinator method.
type modelElectCoord struct {
	cluster.Coordinator
}

func (modelElectCoord) LeaderGraceUntil() time.Duration {
	return 0
}

const (
	modelElectStartMono = 10 * time.Second
	modelElectTimerSpan = time.Hour
)

func sameElectCommand(a, b cluster.Command) bool {
	return a.NodeID == b.NodeID &&
		a.CandidateBootID == b.CandidateBootID &&
		a.CandidateTerm == b.CandidateTerm &&
		a.AuthoritativeRestart == b.AuthoritativeRestart &&
		slices.Equal(a.NewInSync, b.NewInSync)
}

// planElections runs the production Controller.PlanElect against every set
// of nodes that the controller can see as live.  liveness comes from report
// age, so a node that is not partitioned can look dead and a partitioned
// node can still have a fresh report.  each report is the last one that the
// node sent.  the second PlanElect call runs one hour later, so the
// unhealthy-primary and init-primary timers have expired.
func (s *protocolModelState) planElections(numNodes int) []cluster.Command {
	recv := modelElectStartMono + modelElectTimerSpan
	all := make([]cluster.NodeReportState, numNodes)
	for i := range numNodes {
		r := s.replicas[i]
		role := "follower"
		open := false
		term := r.reportedTerm
		if r.reportedRecovering {
			role = "recovering"
		} else if r.reportedOpenTerm > 0 {
			role = "primary"
			open = true
			term = r.reportedOpenTerm
		}
		all[i] = cluster.NodeReportState{
			ReceivedMono: recv,
			Report: cluster.NodeReport{
				NodeID: modelNodeIDs[i],
				BootID: r.reportedBoot,
				Shards: map[uint32]cluster.ShardReport{
					1: {
						ShardID:    1,
						Term:       term,
						LastTerm:   r.reportedTerm,
						DurableLSN: r.reportedLSN,
						AppliedLSN: r.reportedLSN,
						Role:       role,
						Open:       open,
					},
				},
			},
		}
	}
	ctx := context.Background()
	var out []cluster.Command
	for mask := range 1 << numNodes {
		reports := make(map[string]cluster.NodeReportState, numNodes)
		for i := range numNodes {
			if mask&(1<<i) != 0 {
				reports[modelNodeIDs[i]] = all[i]
			}
		}
		ctrl := cluster.NewController(modelElectCoord{}, cluster.ControllerConfig{})
		_ = ctrl.PlanElect(ctx, s.tbl, reports, modelElectStartMono)
		for _, cmd := range ctrl.PlanElect(ctx, s.tbl, reports, recv) {
			dup := slices.ContainsFunc(out, func(c cluster.Command) bool {
				return sameElectCommand(c, cmd)
			})
			if !dup {
				out = append(out, cmd)
			}
		}
	}
	return out
}

type replicaStateKey struct {
	localBoot        uint8
	tableBoot        uint8
	reportedBoot     uint8
	reportedTerm     uint8
	reportedLSN      uint8
	reportedOpenTerm uint8
	reportedRecover  bool
	nodeTableEpoch   uint8
	nodeTerm         uint8
	nodePrimary      int8
	appliedInSync    uint8
	appliedExpanding uint8
	transferTarget   int8
	flags            uint8
	localLeaseExpiry uint8
	openNotBefore    uint8
	acked            [3]uint8
	commitLSN        uint8
	beginReady       uint8
	finishReady      uint8
	durableLen       uint8
	durable          [8]uint16
}

type modelStateKey struct {
	now              uint8
	epoch            uint8
	term             uint8
	minCommittedTerm uint8
	primary          int8
	primaryBoot      uint8
	waitLease        bool
	inSyncMask       uint8
	expandingMask    uint8
	expandingBoot    [3]uint8
	preBarrierMask   uint8
	transferCmd      [6]uint8
	replicas         [3]replicaStateKey
	committedLen     uint8
	committed        [8]uint16
}

func nodeSetMask(nodes []string) uint8 {
	var mask uint8
	for _, nid := range nodes {
		if idx := modelNodeIdx(nid); idx >= 0 {
			mask |= 1 << uint(idx)
		}
	}
	return mask
}

func packLogRec(rec modelLogRec) uint16 {
	var b uint16
	if rec.isBarrier {
		b = 1
	}
	return uint16(rec.term<<8) | uint16(rec.lsn<<1) | b
}

// stateKey packs the state into a comparable key.  it applies no node
// permutation, because Controller.PlanElect breaks ties on the lower NodeID.
// two states that differ only in node names can elect different primaries.
func (s *protocolModelState) stateKey(numNodes int) modelStateKey {
	sr, _ := s.tbl.Shard(1)
	key := modelStateKey{
		now:              uint8(s.now),
		epoch:            uint8(sr.Epoch),
		term:             uint8(sr.Term),
		minCommittedTerm: uint8(sr.MinCommittedTerm),
		primary:          int8(modelNodeIdx(sr.Primary)),
		primaryBoot:      parseModelBootGen(sr.PrimaryBootID),
		waitLease:        sr.WaitLeaseBeforeOpen,
		inSyncMask:       nodeSetMask(sr.InSync),
		expandingMask:    nodeSetMask(sr.Expanding),
		preBarrierMask:   nodeSetMask(sr.PreBarrierInSync),
		committedLen:     uint8(len(s.committed)),
	}
	for i := range numNodes {
		key.expandingBoot[i] = parseModelBootGen(s.expandingBoot[i])
	}
	// a transfer command can apply only at its own epoch, so a command at an
	// older epoch does not change what the state can do.
	if c := s.transferCmd; c.has && c.epoch == sr.Epoch {
		key.transferCmd = [6]uint8{
			uint8(c.from + 1),
			uint8(modelNodeIdx(c.to) + 1),
			uint8(c.epoch),
			uint8(c.term),
			parseModelBootGen(c.fromBoot),
			parseModelBootGen(c.toBoot),
		}
	}
	for i, rec := range s.committed {
		key.committed[i] = packLogRec(rec)
	}
	for i := range numNodes {
		r := s.replicas[i]
		var flags uint8
		if r.serving {
			flags |= 1
		}
		if r.promoting {
			flags |= 2
		}
		if r.partitioned {
			flags |= 4
		}
		if r.plannedTransfer {
			flags |= 8
		}
		if r.recovering {
			flags |= 16
		}
		rk := replicaStateKey{
			localBoot:        uint8(s.boots[i]),
			tableBoot:        parseModelBootGen(s.tbl.Nodes[modelNodeIDs[i]].BootID),
			reportedBoot:     parseModelBootGen(r.reportedBoot),
			reportedTerm:     uint8(r.reportedTerm),
			reportedLSN:      uint8(r.reportedLSN),
			reportedOpenTerm: uint8(r.reportedOpenTerm),
			reportedRecover:  r.reportedRecovering,
			nodeTableEpoch:   uint8(r.nodeTableEpoch),
			nodeTerm:         uint8(r.nodeTerm),
			nodePrimary:      int8(modelNodeIdx(r.nodePrimary)),
			appliedInSync:    nodeSetMask(r.appliedInSync),
			appliedExpanding: nodeSetMask(r.appliedExpanding),
			transferTarget:   int8(modelNodeIdx(r.transferTarget)),
			flags:            flags,
			localLeaseExpiry: uint8(r.localLeaseExpiry),
			openNotBefore:    uint8(r.openNotBefore),
			acked:            r.acked,
			commitLSN:        r.commitLSN,
			beginReady:       r.beginReady,
			finishReady:      r.finishReady,
			durableLen:       uint8(len(r.durable)),
		}
		for j, rec := range r.durable {
			rk.durable[j] = packLogRec(rec)
		}
		key.replicas[i] = rk
	}
	return key
}

func (s *protocolModelState) distinctDataRecordCount(numNodes int) int {
	var seen [16]uint16
	count := 0
	for i := range numNodes {
		for _, rec := range s.replicas[i].durable {
			if rec.isBarrier {
				continue
			}
			packed := packLogRec(rec)
			found := false
			for j := range count {
				if seen[j] == packed {
					found = true
					break
				}
			}
			if !found && count < len(seen) {
				seen[count] = packed
				count++
			}
		}
	}
	return count
}

func (s *protocolModelState) checkInvariants(numNodes int) error {
	if err := s.tbl.ValidateInvariants(); err != nil {
		return fmt.Errorf("Table invariant violated: %v\ntrace:\n  %s", err, s.traceString())
	}
	sr, ok := s.tbl.Shard(1)
	if !ok {
		return fmt.Errorf("shard 1 missing\ntrace:\n  %s", s.traceString())
	}
	pIdx := modelNodeIdx(sr.Primary)
	if pIdx < 0 {
		return fmt.Errorf("invalid table primary %q\ntrace:\n  %s", sr.Primary, s.traceString())
	}

	// Structural invariants for plannedTransfer, recovering, and expanding.
	for i := range numNodes {
		r := s.replicas[i]
		nid := modelNodeIDs[i]
		if r.plannedTransfer {
			if r.serving || r.promoting || r.localLeaseExpiry != 0 || r.transferTarget == "" || r.transferTarget == nid {
				return fmt.Errorf("plannedTransfer invariant violated on %s: serving=%v promoting=%v leaseExp=%d target=%q\ntrace:\n  %s",
					nid, r.serving, r.promoting, r.localLeaseExpiry, r.transferTarget, s.traceString())
			}
		} else if r.transferTarget != "" {
			return fmt.Errorf("transferTarget non-empty while !plannedTransfer on %s: target=%q\ntrace:\n  %s",
				nid, r.transferTarget, s.traceString())
		}
		if r.recovering {
			if r.serving || r.promoting || r.localLeaseExpiry != 0 {
				return fmt.Errorf("recovering single-task-slot invariant violated on %s: serving=%v promoting=%v leaseExp=%d\ntrace:\n  %s",
					nid, r.serving, r.promoting, r.localLeaseExpiry, s.traceString())
			}
		}
	}

	// 1. AtMostOneServingPrimary & ServingPrimaryMatchesTable.
	servingCount := 0
	for i := range numNodes {
		r := s.replicas[i]
		if !r.serving {
			continue
		}
		servingCount++
		nid := modelNodeIDs[i]
		if s.now >= r.localLeaseExpiry || r.nodePrimary != nid || r.promoting || r.recovering || r.plannedTransfer || r.nodeTerm > sr.Term {
			return fmt.Errorf("ServingPrimaryMatchesTable violated on %s: now=%d leaseExp=%d nodePrimary=%s promoting=%v recovering=%v plannedTransfer=%v nodeTerm=%d tableTerm=%d\ntrace:\n  %s",
				nid, s.now, r.localLeaseExpiry, r.nodePrimary, r.promoting, r.recovering, r.plannedTransfer, r.nodeTerm, sr.Term, s.traceString())
		}
		if r.nodeTerm == sr.Term {
			if nid != sr.Primary || s.localBootID(i) != sr.PrimaryBootID || !s.tbl.IsPrimaryBootCurrent(1) || sr.MinCommittedTerm != sr.Term {
				return fmt.Errorf("ServingPrimaryMatchesTable (same term) violated on %s: localBoot=%s table=(p=%s pb=%s minT=%d term=%d)\ntrace:\n  %s",
					nid, s.localBootID(i), sr.Primary, sr.PrimaryBootID, sr.MinCommittedTerm, sr.Term, s.traceString())
			}
		}
		if sr.MinCommittedTerm == sr.Term {
			if nid != sr.Primary || r.nodeTerm != sr.Term || s.localBootID(i) != sr.PrimaryBootID || !s.tbl.IsPrimaryBootCurrent(1) {
				return fmt.Errorf("ServingPrimaryMatchesTable (confirmed term) violated on %s: nodeTerm=%d table=(p=%s pb=%s term=%d)\ntrace:\n  %s",
					nid, r.nodeTerm, sr.Primary, sr.PrimaryBootID, sr.Term, s.traceString())
			}
		}
		if nid != sr.Primary || r.nodeTerm < sr.Term {
			if sr.MinCommittedTerm >= sr.Term || !sr.WaitLeaseBeforeOpen || (nid != sr.Primary && s.replicas[pIdx].serving) {
				return fmt.Errorf("ServingPrimaryMatchesTable (stale lease overlap) violated on %s: nodeTerm=%d table=(p=%s term=%d minT=%d wait=%v) pServing=%v\ntrace:\n  %s",
					nid, r.nodeTerm, sr.Primary, sr.Term, sr.MinCommittedTerm, sr.WaitLeaseBeforeOpen, s.replicas[pIdx].serving, s.traceString())
			}
		}
		// NoCommittedRecordLost + contiguous prefix order on every serving primary.
		if !isLogPrefix(s.committed, r.durable) {
			return fmt.Errorf("NoCommittedRecordLost violated on serving primary %s: committed=%+v is not a contiguous prefix of durable=%+v\ntrace:\n  %s",
				nid, s.committed, r.durable, s.traceString())
		}
	}
	if servingCount > 1 {
		return fmt.Errorf("AtMostOneServingPrimary violated: %d serving primaries\ntrace:\n  %s",
			servingCount, s.traceString())
	}

	// 2.  LeaderCompleteness: authoritative table primary contains every committed
	// record in contiguous prefix order.
	if !isLogPrefix(s.committed, s.replicas[pIdx].durable) {
		return fmt.Errorf("LeaderCompleteness violated on table primary %s: committed=%+v is not a contiguous prefix of durable=%+v\ntrace:\n  %s",
			sr.Primary, s.committed, s.replicas[pIdx].durable, s.traceString())
	}

	// 2b. CommitOnEveryElectable: every record at or below the commit point
	// of any node is in the log of every node that the table can elect, now
	// or after a fresh report.  the election of a node without the record
	// drops it, and the WAL of the first node refuses the truncate.
	for n := range numNodes {
		rn := s.replicas[n]
		if int(rn.commitLSN) > len(rn.durable) {
			return fmt.Errorf("commit point %d of %s is above its log %+v\ntrace:\n  %s",
				rn.commitLSN, modelNodeIDs[n], rn.durable, s.traceString())
		}
		for c := range numNodes {
			rc := s.replicas[c]
			cid := modelNodeIDs[c]
			member := slices.Contains(sr.InSync, cid) ||
				(sr.MinCommittedTerm < sr.Term && slices.Contains(sr.PreBarrierInSync, cid))
			if !member || (rc.reportedTerm < sr.MinCommittedTerm && logLastTerm(rc.durable) < sr.MinCommittedTerm) {
				continue
			}
			for _, rec := range rn.durable[:rn.commitLSN] {
				if !logHasRec(rc.durable, rec) {
					return fmt.Errorf("CommitOnEveryElectable violated: %s committed %+v, which electable %s does not have (durable=%+v)\ntrace:\n  %s",
						modelNodeIDs[n], rec, cid, rc.durable, s.traceString())
				}
			}
		}
	}

	// 3. LogMatching: equal (term, lsn) across any two replicas implies
	// identical index and identical prefix.
	for a := range numNodes {
		la := s.replicas[a].durable
		for b := a + 1; b < numNodes; b++ {
			lb := s.replicas[b].durable
			for i := range la {
				for j := range lb {
					if la[i].term == lb[j].term && la[i].lsn == lb[j].lsn {
						if i != j || !isLogPrefix(la[:i+1], lb) {
							return fmt.Errorf("LogMatching violated between %s[%d]=%+v and %s[%d]=%+v (la=%+v, lb=%+v)\ntrace:\n  %s",
								modelNodeIDs[a], i, la[i], modelNodeIDs[b], j, lb[j], la, lb, s.traceString())
						}
					}
				}
			}
		}
	}

	return nil
}

// TestProtocolBoundedModelChecker runs an exhaustive breadth-first PacificA
// state-space explorer directly against the production cluster.Table.Apply and
// cluster.Controller.PlanElect state machines. It models per-node
// asynchronous table views (including appliedExpanding), discrete monotonic
// lease expiry and WaitLeaseBeforeOpen deadlines (with NO omniscient !leaseHeld
// guard on ElectPrimary), explicit RecTermBarrier append + replication,
// partitioned primary uncommitted writes, non-shrinking RF=3 elections,
// two-phase ShardRow.Expanding (CmdBeginExpand -> CmdExpandInSync /
// CmdAbortExpand), split primary-owned planned TransferPrimary
// (PrepareTransfer -> ProposeTransfer -> CommitTransferPrimary, or the
// same-term confirm and AbortTransfer), follower commit points, ModeRecovering
// single-task-slot suffix truncation (StartRecoverTruncate -> FinishRecover),
// and split Crash/RegisterNode.
//
// the controller sees only the last report of each node.  a primary sees
// only its table views and the acks it recorded from its peers.  commit,
// term barrier, expand and transfer guards read those acks, not the logs of
// other nodes.  every exhaustive case asserts that the state cap is not hit
// and that every action fires at least once.
func TestProtocolBoundedModelChecker(t *testing.T) {
	cases := []struct {
		name              string
		numNodes          int
		rf                int
		maxTerm           uint64
		maxEpoch          uint64
		maxLSN            uint64
		maxBoot           int
		leaseTTL          int
		maxTime           int
		maxPartitioned    int
		maxRebooted       int
		maxControlBudget  int // bound on table epoch bumps + clock ticks + rebooted nodes
		maxCombinedBudget int // maxControlBudget plus distinct data records
		maxStates         int // cap on distinct states.  a run that reaches it fails
		skipInShort       bool
		// noPreConfirmCap lets a promoting primary send the commit point of
		// its replicator before CmdConfirmTermBarrier.  the run must then
		// report wantViolation.
		noPreConfirmCap bool
		wantViolation   string
	}{
		{
			name:              "RF2_PacificA_Exhaustive",
			numNodes:          2,
			rf:                2,
			maxTerm:           3,
			maxEpoch:          6,
			maxLSN:            1,
			maxBoot:           2,
			leaseTTL:          1,
			maxTime:           1,
			maxPartitioned:    1,
			maxRebooted:       1,
			maxControlBudget:  3,
			maxCombinedBudget: 4,
			maxStates:         400_000,
			skipInShort:       false,
		},
		{
			name:              "RF3_PacificA_WritesAndCrashes_Exhaustive",
			numNodes:          3,
			rf:                3,
			maxTerm:           2,
			maxEpoch:          5,
			maxLSN:            1,
			maxBoot:           2,
			leaseTTL:          1,
			maxTime:           1,
			maxPartitioned:    1,
			maxRebooted:       1,
			maxControlBudget:  3,
			maxCombinedBudget: 3,
			maxStates:         3_000_000,
			skipInShort:       true,
		},
		{
			name:              "RF3_PacificA_DoubleFailover_Exhaustive",
			numNodes:          3,
			rf:                3,
			maxTerm:           3,
			maxEpoch:          5,
			maxLSN:            0,
			maxBoot:           1,
			leaseTTL:          1,
			maxTime:           1,
			maxPartitioned:    1,
			maxRebooted:       0,
			maxControlBudget:  3,
			maxCombinedBudget: 3,
			maxStates:         1_500_000,
			skipInShort:       true,
		},
		{
			name:              "RF3_FollowerCommitBeforeConfirm_MustFail",
			numNodes:          3,
			rf:                3,
			maxTerm:           2,
			maxEpoch:          4,
			maxLSN:            0,
			maxBoot:           1,
			leaseTTL:          1,
			maxTime:           1,
			maxPartitioned:    1,
			maxRebooted:       0,
			maxControlBudget:  3,
			maxCombinedBudget: 3,
			maxStates:         1_000_000,
			skipInShort:       false,
			noPreConfirmCap:   true,
			wantViolation:     "CommitOnEveryElectable",
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			if testing.Short() && tc.skipInShort {
				t.Skip("skipping RF3 exhaustive exploration in -short mode")
			}

			initNodes := make([]cluster.NodeRow, tc.numNodes)
			for i := range tc.numNodes {
				initNodes[i] = cluster.NodeRow{
					ID:     modelNodeIDs[i],
					Addr:   modelNodeIDs[i] + ":9000",
					AZ:     fmt.Sprintf("az-%d", i),
					BootID: modelBootID(i, 1),
					Voter:  true,
				}
			}
			initTbl, err := cluster.NewTable().Apply(cluster.Command{
				Type:         cluster.CmdInit,
				Nodes:        initNodes,
				RF:           tc.rf,
				NumRunShards: 1,
			})
			require.NoError(t, err)
			sr0, _ := initTbl.Shard(1)
			p0 := modelNodeIdx(sr0.Primary)
			initTbl, err = initTbl.Apply(cluster.Command{
				Type:           cluster.CmdConfirmTermBarrier,
				ShardID:        1,
				ExpectedEpoch:  sr0.Epoch,
				ExpectedTerm:   sr0.Term,
				NodeID:         sr0.Primary,
				ProposerNodeID: sr0.Primary,
				ProposerBootID: sr0.PrimaryBootID,
				Term:           1,
			})
			require.NoError(t, err)
			sr0, _ = initTbl.Shard(1)
			initEpoch := sr0.Epoch

			initBarrier := modelLogRec{term: 1, lsn: 1, isBarrier: true}
			traces := &modelTraceStore{}
			start := &protocolModelState{
				tbl:       initTbl,
				now:       0,
				boots:     [3]int{1, 1, 1},
				committed: []modelLogRec{initBarrier},
				trace:     traces,
				id:        -1,
				parentID:  -1,
				step:      "Init",
			}
			for i := range tc.numNodes {
				r := modelReplicaState{
					durable:      []modelLogRec{initBarrier},
					reportedTerm: 1,
					reportedLSN:  1,
					reportedBoot: modelBootID(i, 1),
					nodeTerm:     1,
					commitLSN:    1,
				}
				if i == p0 {
					r.reportedOpenTerm = 1
					r.nodeTableEpoch = sr0.Epoch
					r.nodePrimary = sr0.Primary
					r.appliedInSync = slices.Clone(sr0.InSync)
					r.serving = true
					r.localLeaseExpiry = tc.leaseTTL
					for j := range tc.numNodes {
						if j != i {
							r.acked[j] = 1
						}
					}
				}
				start.replicas[i] = r
			}
			require.NoError(t, start.checkInvariants(tc.numNodes))

			visited := make(map[modelStateKey]struct{}, min(tc.maxStates, 65_536))
			visited[start.stateKey(tc.numNodes)] = struct{}{}
			start.id = traces.add(-1, start.step)
			queue := []*protocolModelState{start}
			explored := 0
			maxDepth := 0
			truncated := false
			var foundViolation error
			// fired counts the steps of each action, and of each tagged
			// coverage case, that stay inside the bounds.  steps into a
			// state that was already seen count too.
			fired := map[string]int{}

			// the epoch bump of ConfirmTermBarrier in the current term is free.
			// without the refund, a failover with a data write cannot also
			// tick past WaitLeaseBeforeOpen and confirm its barrier.
			withinBudget := func(st *protocolModelState) bool {
				srCheck, _ := st.tbl.Shard(1)
				ctrlBudget := int(srCheck.Epoch-initEpoch) + st.now + st.countRebooted(tc.numNodes)
				if srCheck.Term > 1 && srCheck.MinCommittedTerm == srCheck.Term {
					ctrlBudget--
				}
				if tc.maxControlBudget > 0 && ctrlBudget > tc.maxControlBudget {
					return false
				}
				if tc.maxCombinedBudget > 0 && ctrlBudget+st.distinctDataRecordCount(tc.numNodes) > tc.maxCombinedBudget {
					return false
				}
				return true
			}

			enqueue := func(next *protocolModelState) {
				if foundViolation != nil {
					return
				}
				if !withinBudget(next) {
					return
				}
				action := next.step
				if k := strings.IndexByte(action, '('); k >= 0 {
					action = action[:k]
				}
				fired[action]++
				for _, tag := range next.tags {
					fired[tag]++
				}
				next.tags = nil
				key := next.stateKey(tc.numNodes)
				if _, seen := visited[key]; seen {
					return
				}
				if invErr := next.checkInvariants(tc.numNodes); invErr != nil {
					foundViolation = invErr
					return
				}
				if len(visited) >= tc.maxStates {
					truncated = true
					return
				}
				visited[key] = struct{}{}
				next.id = traces.add(next.parentID, next.step)
				queue = append(queue, next)
			}

			for len(queue) > 0 && foundViolation == nil {
				cur := queue[0]
				queue[0] = nil
				queue = queue[1:]
				explored++
				if cur.depth > maxDepth {
					maxDepth = cur.depth
				}

				sr, _ := cur.tbl.Shard(1)

				// 0. Tick: advance discrete monotonic clock, expiring elapsed leases
				// and satisfying WaitLeaseBeforeOpen deadlines.
				if cur.now < tc.maxTime {
					nextNow := cur.now + 1
					ns := cur.clone(fmt.Sprintf("Tick(%d->%d)", cur.now, nextNow))
					ns.now = nextNow
					for i := range tc.numNodes {
						if nextNow >= ns.replicas[i].localLeaseExpiry {
							ns.replicas[i].serving = false
							ns.replicas[i].localLeaseExpiry = 0
						}
						if nextNow >= ns.replicas[i].openNotBefore {
							ns.replicas[i].openNotBefore = 0
						}
					}
					enqueue(ns)
				}

				// 1. DeliverTable(n): asynchronous Replica.ApplyTable +
				// Replicator.UpdateMembers delivery. Preserves same-term
				// plannedTransfer fencing and enforces ModeRecovering single
				// task slot (no promotion while recovering).
				for i := range tc.numNodes {
					r := cur.replicas[i]
					if r.partitioned {
						continue
					}
					nid := modelNodeIDs[i]
					isAuthPrimary := sr.Primary == nid && cur.localBootID(i) == sr.PrimaryBootID
					fencedTransfer := isAuthPrimary && r.plannedTransfer && r.nodeTerm == sr.Term
					effectivePrimary := isAuthPrimary && !fencedTransfer && !r.recovering
					enteringNewPromotion := effectivePrimary && sr.MinCommittedTerm < sr.Term && (r.nodeTerm < sr.Term || r.nodePrimary != nid)
					var targetPrimary string
					var targetISR, targetExp []string
					var targetEpoch uint64
					if effectivePrimary {
						targetPrimary = nid
						targetISR = sr.InSync
						targetExp = sr.Expanding
						targetEpoch = sr.Epoch
					}
					targetPlannedTransfer := fencedTransfer
					targetTransferTarget := ""
					if fencedTransfer {
						targetTransferTarget = r.transferTarget
					}
					needsUpdate := r.nodeTerm != sr.Term ||
						r.nodePrimary != targetPrimary ||
						r.nodeTableEpoch != targetEpoch ||
						!slices.Equal(r.appliedInSync, targetISR) ||
						!slices.Equal(r.appliedExpanding, targetExp) ||
						r.plannedTransfer != targetPlannedTransfer ||
						r.transferTarget != targetTransferTarget ||
						(!effectivePrimary && (r.serving || r.promoting || r.localLeaseExpiry > 0 || r.openNotBefore > 0))
					if !needsUpdate {
						continue
					}
					ns := cur.clone(fmt.Sprintf("DeliverTable(%s, e=%d, t=%d)", nid, sr.Epoch, sr.Term))
					nr := &ns.replicas[i]
					nr.nodeTerm = sr.Term
					nr.nodeTableEpoch = targetEpoch
					nr.nodePrimary = targetPrimary
					nr.appliedInSync = slices.Clone(targetISR)
					nr.appliedExpanding = slices.Clone(targetExp)
					nr.plannedTransfer = targetPlannedTransfer
					nr.transferTarget = targetTransferTarget
					if enteringNewPromotion {
						nr.serving = false
						nr.promoting = true
						nr.localLeaseExpiry = 0
						if sr.WaitLeaseBeforeOpen {
							nr.openNotBefore = cur.now + tc.leaseTTL
						} else {
							nr.openNotBefore = 0
						}
						nr.resetPrimarySession()
					} else if !effectivePrimary {
						nr.serving = false
						nr.promoting = false
						nr.localLeaseExpiry = 0
						nr.openNotBefore = 0
						nr.resetPrimarySession()
					} else {
						ns.refreshAllExpandReady(i, tc.numNodes)
					}
					enqueue(ns)
				}

				// 2. SendReport(n): table-gated heartbeat renewal + report delivery.
				// the report carries the role and term from before the reply.
				for i := range tc.numNodes {
					r := cur.replicas[i]
					nid := modelNodeIDs[i]
					curBoot := cur.localBootID(i)
					if r.partitioned || curBoot != cur.tbl.Nodes[nid].BootID {
						continue
					}
					isAuthPrimary := cur.isPrimaryLocalBootCurrent(sr, i)
					fencedTransfer := isAuthPrimary && r.plannedTransfer && r.nodeTerm == sr.Term
					effectivePrimary := isAuthPrimary && !fencedTransfer && !r.recovering
					enteringNewPromotion := effectivePrimary && sr.MinCommittedTerm < sr.Term && (r.nodeTerm < sr.Term || r.nodePrimary != nid)
					canReopen := effectivePrimary && !enteringNewPromotion && !r.promoting && sr.MinCommittedTerm == sr.Term
					var targetPrimary string
					var targetISR, targetExp []string
					var targetEpoch uint64
					if effectivePrimary {
						targetPrimary = nid
						targetISR = sr.InSync
						targetExp = sr.Expanding
						targetEpoch = sr.Epoch
					}
					targetPlannedTransfer := fencedTransfer
					targetTransferTarget := ""
					if fencedTransfer {
						targetTransferTarget = r.transferTarget
					}
					curTerm := logLastTerm(r.durable)
					curLSN := logLastLSN(r.durable)
					curOpenTerm := r.reportOpenTerm()
					reportChanged := r.reportedTerm != curTerm ||
						r.reportedLSN != curLSN ||
						r.reportedBoot != curBoot ||
						r.reportedOpenTerm != curOpenTerm ||
						r.reportedRecovering != r.recovering
					var leaseNeedsUpdate bool
					if effectivePrimary {
						leaseNeedsUpdate = r.localLeaseExpiry < cur.now+tc.leaseTTL ||
							enteringNewPromotion ||
							r.nodeTerm != sr.Term ||
							r.nodeTableEpoch != targetEpoch ||
							r.nodePrimary != targetPrimary ||
							!slices.Equal(r.appliedInSync, targetISR) ||
							!slices.Equal(r.appliedExpanding, targetExp) ||
							r.plannedTransfer != targetPlannedTransfer ||
							r.transferTarget != targetTransferTarget ||
							(canReopen && !r.serving)
					} else {
						leaseNeedsUpdate = r.localLeaseExpiry > 0 || r.serving || r.promoting ||
							r.nodeTerm != sr.Term || r.nodeTableEpoch != targetEpoch ||
							r.nodePrimary != targetPrimary ||
							!slices.Equal(r.appliedInSync, targetISR) ||
							!slices.Equal(r.appliedExpanding, targetExp) ||
							r.plannedTransfer != targetPlannedTransfer ||
							r.transferTarget != targetTransferTarget
					}
					if !reportChanged && !leaseNeedsUpdate {
						continue
					}
					ns := cur.clone(fmt.Sprintf("SendReport(%s, boot=%s, lsn=%d)", nid, curBoot, curLSN))
					nr := &ns.replicas[i]
					nr.reportedTerm = curTerm
					nr.reportedLSN = curLSN
					nr.reportedBoot = curBoot
					nr.reportedOpenTerm = curOpenTerm
					nr.reportedRecovering = r.recovering
					nr.nodeTerm = sr.Term
					nr.nodeTableEpoch = targetEpoch
					nr.nodePrimary = targetPrimary
					nr.appliedInSync = slices.Clone(targetISR)
					nr.appliedExpanding = slices.Clone(targetExp)
					nr.plannedTransfer = targetPlannedTransfer
					nr.transferTarget = targetTransferTarget
					if effectivePrimary {
						nr.localLeaseExpiry = cur.now + tc.leaseTTL
						if enteringNewPromotion {
							nr.serving = false
							nr.promoting = true
							if sr.WaitLeaseBeforeOpen {
								nr.openNotBefore = cur.now + tc.leaseTTL
							} else {
								nr.openNotBefore = 0
							}
							nr.resetPrimarySession()
						} else {
							if canReopen {
								nr.serving = true
							}
							ns.refreshAllExpandReady(i, tc.numNodes)
						}
					} else {
						nr.localLeaseExpiry = 0
						nr.serving = false
						nr.promoting = false
						nr.openNotBefore = 0
						nr.resetPrimarySession()
					}
					enqueue(ns)
				}

				// 3. ClientWrite(p): permitted whenever p believes it is serving
				// with an unexpired local lease, EVEN IF p is partitioned or stale!
				for i := range tc.numNodes {
					p := cur.replicas[i]
					pid := modelNodeIDs[i]
					if !p.serving || p.recovering || cur.now >= p.localLeaseExpiry || p.nodePrimary != pid || dataRecordCount(p.durable) >= tc.maxLSN {
						continue
					}
					nextRec := modelLogRec{term: p.nodeTerm, lsn: logLastLSN(p.durable) + 1, isBarrier: false}
					ns := cur.clone(fmt.Sprintf("ClientWrite(%s, t=%d, lsn=%d, part=%v)", pid, nextRec.term, nextRec.lsn, p.partitioned))
					ns.replicas[i].durable = append(ns.replicas[i].durable, nextRec)
					if p.partitioned {
						ns.tags = append(ns.tags, "ClientWrite+partitioned")
					}
					enqueue(ns)
				}

				// 4. PromoteAppendBarrier(p): newly promoted primary durably appends
				// RecTermBarrier(nodeTerm) once per term before replicating across InSync.
				for i := range tc.numNodes {
					p := cur.replicas[i]
					pid := modelNodeIDs[i]
					if !p.promoting || p.serving || p.recovering || p.nodePrimary != pid || logLastTerm(p.durable) >= p.nodeTerm {
						continue
					}
					barrierRec := modelLogRec{term: p.nodeTerm, lsn: logLastLSN(p.durable) + 1, isBarrier: true}
					ns := cur.clone(fmt.Sprintf("PromoteAppendBarrier(%s, t=%d, lsn=%d)", pid, barrierRec.term, barrierRec.lsn))
					ns.replicas[i].durable = append(ns.replicas[i].durable, barrierRec)
					enqueue(ns)
				}

				// 5a. StartRecoverTruncate(p, f): ModeRecovering single-task-slot
				// WAL-first suffix truncation when f contains a conflicting suffix.
				for i := range tc.numNodes {
					p := cur.replicas[i]
					pid := modelNodeIDs[i]
					activePrimary := p.isStreaming(cur.now)
					if !activePrimary || p.recovering || p.nodePrimary != pid || p.partitioned {
						continue
					}
					for j := range tc.numNodes {
						if j == i {
							continue
						}
						f := cur.replicas[j]
						if f.recovering || f.partitioned || p.nodeTerm < f.nodeTerm || p.nodeTerm < logLastTerm(f.durable) {
							continue
						}
						if p.nodeTerm == f.nodeTerm && (f.serving || f.promoting) {
							continue
						}
						anchor := matchingPrefixLen(p.durable, f.durable)
						if anchor >= len(f.durable) {
							continue
						}
						// the WAL refuses a truncate below the commit point.
						if anchor < int(f.commitLSN) {
							continue
						}
						ns := cur.clone(fmt.Sprintf("StartRecoverTruncate(%s->%s, anchor=%d, oldLen=%d)", pid, modelNodeIDs[j], anchor, len(f.durable)))
						nf := &ns.replicas[j]
						nf.durable = slices.Clone(f.durable[:anchor])
						nf.recovering = true
						nf.nodeTableEpoch = 0
						nf.nodeTerm = p.nodeTerm
						nf.nodePrimary = ""
						nf.appliedInSync = nil
						nf.appliedExpanding = nil
						nf.serving = false
						nf.promoting = false
						if p.nodeTerm > f.nodeTerm {
							nf.plannedTransfer = false
							nf.transferTarget = ""
						}
						nf.localLeaseExpiry = 0
						nf.openNotBefore = 0
						nf.resetPrimarySession()
						enqueue(ns)
					}
				}

				// 5b. FinishRecover(f): exit ModeRecovering back to follower state.
				for i := range tc.numNodes {
					if !cur.replicas[i].recovering {
						continue
					}
					ns := cur.clone(fmt.Sprintf("FinishRecover(%s)", modelNodeIDs[i]))
					ns.replicas[i].recovering = false
					enqueue(ns)
				}

				// 6. ReplicateRecord(p, f) and AckPeer(p, f).  f appends the next
				// record of p, or f already contains the whole log of p.  f then acks
				// its log length to p.  a higher-term batch also deposes f.
				for i := range tc.numNodes {
					p := cur.replicas[i]
					pid := modelNodeIDs[i]
					activePrimary := p.isStreaming(cur.now)
					if !activePrimary || p.recovering || p.nodePrimary != pid || p.partitioned {
						continue
					}
					for j := range tc.numNodes {
						if j == i {
							continue
						}
						f := cur.replicas[j]
						if f.recovering || f.partitioned || p.nodeTerm < f.nodeTerm || p.nodeTerm < logLastTerm(f.durable) {
							continue
						}
						if p.nodeTerm == f.nodeTerm && (f.serving || f.promoting) {
							continue
						}
						if matchingPrefixLen(p.durable, f.durable) != len(f.durable) {
							continue
						}
						var ns *protocolModelState
						switch {
						case len(f.durable) < len(p.durable):
							nextRec := p.durable[len(f.durable)]
							ns = cur.clone(fmt.Sprintf("Replicate(%s->%s, t=%d, lsn=%d, b=%v)", pid, modelNodeIDs[j], nextRec.term, nextRec.lsn, nextRec.isBarrier))
							ns.replicas[j].durable = append(ns.replicas[j].durable, nextRec)
						case int(p.acked[j]) < len(f.durable):
							ns = cur.clone(fmt.Sprintf("AckPeer(%s<-%s, len=%d)", pid, modelNodeIDs[j], len(f.durable)))
						default:
							continue
						}
						nf := &ns.replicas[j]
						if p.nodeTerm > f.nodeTerm {
							nf.nodeTableEpoch = 0
							nf.appliedInSync = nil
							nf.appliedExpanding = nil
							nf.serving = false
							nf.promoting = false
							nf.plannedTransfer = false
							nf.transferTarget = ""
							nf.localLeaseExpiry = 0
							nf.openNotBefore = 0
						}
						nf.nodeTerm = p.nodeTerm
						nf.nodePrimary = ""
						nf.resetPrimarySession()
						ns.noteAck(i, j)
						enqueue(ns)
					}
				}

				// 6b. FollowerCommit(p, f).  a batch or heartbeat of p carries a
				// commit point, and f moves its own commit point to the lower of
				// that point and its log length.  f has a prefix of the log of p.
				// a promoting p sends the commit point that it started at, so a
				// follower never commits the barrier before CmdConfirmTermBarrier.
				for i := range tc.numNodes {
					p := cur.replicas[i]
					pid := modelNodeIDs[i]
					if !p.isStreaming(cur.now) || p.recovering || p.nodePrimary != pid || p.partitioned {
						continue
					}
					sent := int(p.commitLSN)
					if p.promoting && tc.noPreConfirmCap {
						if b := termBarrierIdx(p.durable, p.nodeTerm); b >= 0 {
							for n := len(p.durable); n > b; n-- {
								if cur.quorumAcked(i, n) {
									sent = max(sent, n)
									break
								}
							}
						}
					}
					for j := range tc.numNodes {
						f := cur.replicas[j]
						if j == i || f.recovering || f.partitioned || f.nodeTerm != p.nodeTerm || f.nodePrimary == modelNodeIDs[j] {
							continue
						}
						if !isLogPrefix(f.durable, p.durable) {
							continue
						}
						next := min(sent, len(f.durable))
						if next <= int(f.commitLSN) {
							continue
						}
						ns := cur.clone(fmt.Sprintf("FollowerCommit(%s->%s, commit=%d)", pid, modelNodeIDs[j], next))
						ns.replicas[j].commitLSN = uint8(next)
						enqueue(ns)
					}
				}

				// 7. CommitRecord(p) commits the next record when every member of
				// appliedInSync and appliedExpanding acked it.  the views of p can
				// be stale.
				for i := range tc.numNodes {
					p := cur.replicas[i]
					pid := modelNodeIDs[i]
					if !p.serving || p.recovering || cur.now >= p.localLeaseExpiry || p.nodePrimary != pid {
						continue
					}
					for idx, rec := range p.durable {
						if logHasRec(cur.committed, rec) {
							continue
						}
						if cur.quorumAcked(i, idx+1) {
							ns := cur.clone(fmt.Sprintf("Commit(%s, idx=%d, t=%d, lsn=%d)", pid, idx, rec.term, rec.lsn))
							ns.committed = append(ns.committed, rec)
							ns.replicas[i].commitLSN = uint8(idx + 1)
							enqueue(ns)
						}
						break
					}
				}

				// 8a. Crash(n): local process restart ONLY (allowed even during
				// ModeRecovering); does NOT yet commit CmdRegisterNode or refresh
				// controller-visible reports.
				for i := range tc.numNodes {
					if cur.boots[i] >= tc.maxBoot || cur.localBootID(i) != cur.tbl.Nodes[modelNodeIDs[i]].BootID {
						continue
					}
					if cur.boots[i] == 1 && tc.maxRebooted > 0 && cur.countRebooted(tc.numNodes) >= tc.maxRebooted {
						continue
					}
					nextBoot := cur.boots[i] + 1
					bootID := modelBootID(i, nextBoot)
					ns := cur.clone(fmt.Sprintf("Crash(%s, localBoot=%s)", modelNodeIDs[i], bootID))
					ns.boots[i] = nextBoot
					nr := &ns.replicas[i]
					nr.nodeTableEpoch = 0
					nr.nodeTerm = logLastTerm(nr.durable)
					nr.nodePrimary = ""
					nr.appliedInSync = nil
					nr.appliedExpanding = nil
					nr.serving = false
					nr.promoting = false
					nr.recovering = false
					nr.plannedTransfer = false
					nr.transferTarget = ""
					nr.localLeaseExpiry = 0
					nr.openNotBefore = 0
					nr.resetPrimarySession()
					enqueue(ns)
				}

				// 8b. RegisterNode(n): commits CmdRegisterNode via real Table.Apply
				// and refreshes the node's report.
				for i := range tc.numNodes {
					nid := modelNodeIDs[i]
					localBoot := cur.localBootID(i)
					if localBoot == cur.tbl.Nodes[nid].BootID || cur.replicas[i].partitioned {
						continue
					}
					nextTbl, err := cur.tbl.Apply(cluster.Command{
						Type: cluster.CmdRegisterNode,
						Node: cluster.NodeRow{
							ID:     nid,
							BootID: localBoot,
						},
					})
					if err != nil {
						t.Fatalf("CmdRegisterNode failed unexpectedly: %v", err)
					}
					ns := cur.clone(fmt.Sprintf("RegisterNode(%s, %s)", nid, localBoot))
					ns.tbl = nextTbl
					nr := &ns.replicas[i]
					nr.reportedTerm = logLastTerm(nr.durable)
					nr.reportedLSN = logLastLSN(nr.durable)
					nr.reportedBoot = localBoot
					nr.reportedOpenTerm = nr.reportOpenTerm()
					nr.reportedRecovering = nr.recovering
					enqueue(ns)
				}

				// 8c. TogglePartition(n): isolate or heal a node from peers and coordinator.
				for i := range tc.numNodes {
					if !cur.replicas[i].partitioned && tc.maxPartitioned > 0 && cur.countPartitioned(tc.numNodes) >= tc.maxPartitioned {
						continue
					}
					ns := cur.clone(fmt.Sprintf("TogglePartition(%s->%v)", modelNodeIDs[i], !cur.replicas[i].partitioned))
					ns.replicas[i].partitioned = !ns.replicas[i].partitioned
					enqueue(ns)
				}

				// 9. ShrinkInSync(p, f): strictly primary-proposed via real
				// Table.Apply(CmdShrinkInSync) with mandatory Proposer/Boot/Term/Epoch.
				if sr.Epoch < tc.maxEpoch {
					for i := range tc.numNodes {
						p := cur.replicas[i]
						pid := modelNodeIDs[i]
						if !cur.isPrimaryLocalBootCurrent(sr, i) || p.nodePrimary != pid || p.nodeTerm != sr.Term || p.nodeTableEpoch != sr.Epoch || p.recovering || (!p.serving && !p.promoting) || cur.now >= p.localLeaseExpiry || p.partitioned || len(p.appliedInSync) <= 1 {
							continue
						}
						if !slices.Equal(p.appliedInSync, sr.InSync) || !slices.Equal(p.appliedExpanding, sr.Expanding) {
							continue
						}
						for _, fid := range p.appliedInSync {
							if fid == pid {
								continue
							}
							nextTbl, err := cur.tbl.Apply(cluster.Command{
								Type:           cluster.CmdShrinkInSync,
								ShardID:        1,
								ExpectedEpoch:  p.nodeTableEpoch,
								ExpectedTerm:   p.nodeTerm,
								ProposerNodeID: pid,
								ProposerBootID: cur.localBootID(i),
								NodeID:         fid,
							})
							if err != nil {
								continue
							}
							ns := cur.clone(fmt.Sprintf("ShrinkInSync(%s removes %s)", pid, fid))
							ns.tbl = nextTbl
							enqueue(ns)
						}
					}
				}

				// 10a. BeginExpand(p, f) follows Replica.handleBeginExpand.  p is in
				// ModePrimary, the cached table names p as primary of its term and
				// does not list f, and f acked p up to the commit point.
				// Table.Apply(CmdBeginExpand) checks the rest.  the candidate boot
				// comes from the table, not from the ack.
				if sr.Epoch < tc.maxEpoch {
					for i := range tc.numNodes {
						p := cur.replicas[i]
						pid := modelNodeIDs[i]
						if !p.isModePrimary(pid) || p.nodeTerm != sr.Term || sr.Primary != pid || p.partitioned || p.beginReady == 0 {
							continue
						}
						for j := range tc.numNodes {
							fid := modelNodeIDs[j]
							if p.beginReady&(1<<uint(j)) == 0 || slices.Contains(sr.InSync, fid) || slices.Contains(sr.Expanding, fid) {
								continue
							}
							candBoot := cur.tbl.Nodes[fid].BootID
							nextTbl, err := cur.tbl.Apply(cluster.Command{
								Type:            cluster.CmdBeginExpand,
								ShardID:         1,
								ExpectedEpoch:   sr.Epoch,
								ExpectedTerm:    p.nodeTerm,
								ProposerNodeID:  pid,
								ProposerBootID:  cur.localBootID(i),
								CandidateBootID: candBoot,
								NodeID:          fid,
							})
							if err != nil {
								continue
							}
							ns := cur.clone(fmt.Sprintf("BeginExpand(%s starts %s, boot=%s, acked=%d, head=%d)", pid, fid, candBoot, p.acked[j], len(p.durable)))
							ns.tbl = nextTbl
							ns.expandingBoot[j] = candBoot
							if int(p.acked[j]) < len(p.durable) {
								ns.tags = append(ns.tags, "BeginExpand+lagging")
							}
							enqueue(ns)
						}
					}
				}

				// 10b. CommitExpandInSync(p, f) follows Replica.handleExpandingReady.
				// p is in ModePrimary, the cached table lists f in Expanding, and f
				// acked the head of p while p saw f in appliedExpanding.
				if sr.Epoch < tc.maxEpoch && len(sr.Expanding) > 0 {
					for i := range tc.numNodes {
						p := cur.replicas[i]
						pid := modelNodeIDs[i]
						if !p.isModePrimary(pid) || p.nodeTerm != sr.Term || sr.Primary != pid || p.partitioned || p.finishReady == 0 {
							continue
						}
						for _, fid := range sr.Expanding {
							j := modelNodeIdx(fid)
							if p.finishReady&(1<<uint(j)) == 0 {
								continue
							}
							nextTbl, err := cur.tbl.Apply(cluster.Command{
								Type:            cluster.CmdExpandInSync,
								ShardID:         1,
								ExpectedEpoch:   sr.Epoch,
								ExpectedTerm:    p.nodeTerm,
								ProposerNodeID:  pid,
								ProposerBootID:  cur.localBootID(i),
								CandidateBootID: cur.expandingBoot[j],
								NodeID:          fid,
							})
							if err != nil {
								continue
							}
							ns := cur.clone(fmt.Sprintf("CommitExpandInSync(%s adds %s, acked=%d, head=%d)", pid, fid, p.acked[j], len(p.durable)))
							ns.tbl = nextTbl
							ns.expandingBoot[j] = ""
							if int(p.acked[j]) < len(p.durable) {
								ns.tags = append(ns.tags, "CommitExpandInSync+lagging")
							}
							enqueue(ns)
						}
					}
				}

				// 10c. AbortExpand(p, f): primary-proposed removal of f from
				// ShardRow.Expanding via real Table.Apply(CmdAbortExpand).
				if sr.Epoch < tc.maxEpoch && len(sr.Expanding) > 0 {
					for i := range tc.numNodes {
						p := cur.replicas[i]
						pid := modelNodeIDs[i]
						if !cur.isPrimaryLocalBootCurrent(sr, i) || p.nodePrimary != pid || p.nodeTerm != sr.Term || p.recovering || p.partitioned {
							continue
						}
						for _, fid := range sr.Expanding {
							j := modelNodeIdx(fid)
							nextTbl, err := cur.tbl.Apply(cluster.Command{
								Type:           cluster.CmdAbortExpand,
								ShardID:        1,
								ExpectedEpoch:  sr.Epoch,
								ExpectedTerm:   p.nodeTerm,
								ProposerNodeID: pid,
								ProposerBootID: cur.localBootID(i),
								NodeID:         fid,
							})
							if err != nil {
								continue
							}
							ns := cur.clone(fmt.Sprintf("AbortExpand(%s aborts %s)", pid, fid))
							ns.tbl = nextTbl
							ns.expandingBoot[j] = ""
							enqueue(ns)
						}
					}
				}

				// 11. ElectPrimary.  the production Controller.PlanElect decides the
				// trigger, the candidate and NewInSync from the table and the last
				// report of each node.  it reads no partition, lease or log state.
				if sr.Term < tc.maxTerm && sr.Epoch < tc.maxEpoch {
					for _, cmd := range cur.planElections(tc.numNodes) {
						nextTbl, err := cur.tbl.Apply(cmd)
						if err != nil {
							continue
						}
						ns := cur.clone(fmt.Sprintf("ElectPrimary(%s, term=%d->%d, auth=%v, isr=%v)",
							cmd.NodeID, sr.Term, sr.Term+1, cmd.AuthoritativeRestart, cmd.NewInSync))
						ns.tbl = nextTbl
						ns.expandingBoot = [3]string{}
						if len(cmd.NewInSync) > 1 {
							ns.tags = append(ns.tags, "ElectPrimary+nonShrinking")
						}
						if cmd.AuthoritativeRestart {
							ns.tags = append(ns.tags, "ElectPrimary+authoritativeRestart")
						}
						enqueue(ns)
					}
				}

				// 12. ConfirmTermBarrier(p) needs the WaitLeaseBeforeOpen wait to
				// end, a valid lease, no recovery, and an ack of the term barrier
				// from every member of the quorum view of p.
				if sr.Epoch < tc.maxEpoch && sr.MinCommittedTerm < sr.Term {
					for i := range tc.numNodes {
						p := cur.replicas[i]
						pid := modelNodeIDs[i]
						if !cur.isPrimaryLocalBootCurrent(sr, i) || !p.promoting || p.serving || p.recovering || p.partitioned || p.nodePrimary != pid || p.nodeTerm != sr.Term || p.nodeTableEpoch != sr.Epoch {
							continue
						}
						if cur.now < p.openNotBefore || cur.now >= p.localLeaseExpiry {
							continue
						}
						barrierIdx := termBarrierIdx(p.durable, p.nodeTerm)
						if barrierIdx < 0 || !cur.quorumAcked(i, barrierIdx+1) {
							continue
						}
						nextTbl, err := cur.tbl.Apply(cluster.Command{
							Type:           cluster.CmdConfirmTermBarrier,
							ShardID:        1,
							ExpectedEpoch:  p.nodeTableEpoch,
							ExpectedTerm:   p.nodeTerm,
							NodeID:         pid,
							ProposerNodeID: pid,
							ProposerBootID: cur.localBootID(i),
							Term:           p.nodeTerm,
						})
						if err != nil {
							continue
						}
						nextSR, _ := nextTbl.Shard(1)
						ns := cur.clone(fmt.Sprintf("ConfirmTermBarrier(%s, term=%d)", pid, p.nodeTerm))
						ns.tbl = nextTbl
						ns.replicas[i].nodeTableEpoch = nextSR.Epoch
						ns.replicas[i].promoting = false
						ns.replicas[i].serving = true
						ns.replicas[i].openNotBefore = 0
						ns.replicas[i].commitLSN = uint8(len(p.durable))
						for _, rec := range p.durable {
							if !logHasRec(ns.committed, rec) {
								ns.committed = append(ns.committed, rec)
							}
						}
						if sr.WaitLeaseBeforeOpen {
							ns.tags = append(ns.tags, "ConfirmTermBarrier+waitLease")
						}
						if dataRecordCount(p.durable) > 0 {
							ns.tags = append(ns.tags, "ConfirmTermBarrier+data")
							if sr.WaitLeaseBeforeOpen {
								ns.tags = append(ns.tags, "ConfirmTermBarrier+waitLease+data")
							}
						}
						enqueue(ns)
					}
				}

				// 13a. PrepareTransfer(from, to) follows Replica.handleTransferPrimary
				// and runTransferTask up to the fence.  from is in ModePrimary with a
				// valid lease, to is in its InSync view, and FlushPeers saw every
				// quorum member ack the head.  FlushPeers commits the head, then
				// from fences and stops its Replicator.
				if sr.Term < tc.maxTerm && sr.Epoch < tc.maxEpoch {
					for i := range tc.numNodes {
						from := cur.replicas[i]
						fromID := modelNodeIDs[i]
						if !from.isModePrimary(fromID) || !from.serving || cur.now >= from.localLeaseExpiry || from.partitioned || from.transferTarget != "" {
							continue
						}
						if !cur.quorumAcked(i, len(from.durable)) {
							continue
						}
						for _, tid := range from.appliedInSync {
							if tid == fromID {
								continue
							}
							ns := cur.clone(fmt.Sprintf("PrepareTransfer(%s->%s, term=%d)", fromID, tid, from.nodeTerm))
							for _, rec := range from.durable {
								if !logHasRec(ns.committed, rec) {
									ns.committed = append(ns.committed, rec)
								}
							}
							nf := &ns.replicas[i]
							nf.commitLSN = uint8(len(from.durable))
							nf.plannedTransfer = true
							nf.transferTarget = tid
							nf.nodePrimary = ""
							nf.appliedInSync = nil
							nf.appliedExpanding = nil
							nf.serving = false
							nf.promoting = false
							nf.localLeaseExpiry = 0
							nf.openNotBefore = 0
							nf.resetPrimarySession()
							enqueue(ns)
						}
					}
				}

				// 13b. ProposeTransfer(from).  the fenced from proposes
				// CmdTransferPrimary at the epoch of the table.  the command stays
				// in the network, where it can be delayed or sent again.
				if sr.Term < tc.maxTerm && sr.Epoch < tc.maxEpoch && sr.MinCommittedTerm == sr.Term {
					for i := range tc.numNodes {
						from := cur.replicas[i]
						fromID := modelNodeIDs[i]
						if !from.plannedTransfer || from.transferTarget == "" || !cur.isPrimaryLocalBootCurrent(sr, i) || from.nodeTerm != sr.Term {
							continue
						}
						tid := from.transferTarget
						cmd := modelTransferCmd{
							has:      true,
							from:     i,
							to:       tid,
							epoch:    sr.Epoch,
							term:     from.nodeTerm,
							fromBoot: cur.localBootID(i),
							toBoot:   cur.tbl.Nodes[tid].BootID,
						}
						if cur.transferCmd == cmd {
							continue
						}
						ns := cur.clone(fmt.Sprintf("ProposeTransfer(%s->%s, epoch=%d)", fromID, tid, sr.Epoch))
						ns.transferCmd = cmd
						enqueue(ns)
					}
				}

				// 13c. CommitTransferPrimary(from, to): the real Table.Apply takes
				// the command from the network.  it reads no local state of from,
				// so a delayed copy applies whenever the table accepts it.
				if c := cur.transferCmd; c.has && sr.Term < tc.maxTerm && sr.Epoch < tc.maxEpoch {
					fromID := modelNodeIDs[c.from]
					nextTbl, err := cur.tbl.Apply(cluster.Command{
						Type:            cluster.CmdTransferPrimary,
						ShardID:         1,
						ExpectedEpoch:   c.epoch,
						ExpectedTerm:    c.term,
						ProposerNodeID:  fromID,
						ProposerBootID:  c.fromBoot,
						FromNode:        fromID,
						ToNode:          c.to,
						CandidateBootID: c.toBoot,
					})
					if err == nil {
						ns := cur.clone(fmt.Sprintf("CommitTransferPrimary(%s->%s, term=%d->%d)", fromID, c.to, sr.Term, sr.Term+1))
						ns.tbl = nextTbl
						ns.expandingBoot = [3]string{}
						ns.transferCmd = modelTransferCmd{}
						enqueue(ns)
					}
				}

				// 13d. AbortTransfer(from) follows Replica.restoreAfterTransferAbort.
				// from proposes CmdConfirmTermBarrier at its own term, which moves
				// the epoch, so no copy of its CmdTransferPrimary can apply.  only
				// then it clears plannedTransfer, keeps serving=false and
				// localLeaseExpiry=0, and reopens through a fresh SendReport(from).
				// KNOWN LIMITATION: this guard reads the committed table.
				// production reads a table cache that can lag, which this model
				// does not cover.
				for i := range tc.numNodes {
					from := cur.replicas[i]
					fromID := modelNodeIDs[i]
					if sr.Epoch >= tc.maxEpoch || !from.plannedTransfer || !cur.isPrimaryLocalBootCurrent(sr, i) || from.nodeTerm != sr.Term || from.partitioned {
						continue
					}
					nextTbl, err := cur.tbl.Apply(cluster.Command{
						Type:           cluster.CmdConfirmTermBarrier,
						ShardID:        1,
						ExpectedEpoch:  sr.Epoch,
						ExpectedTerm:   sr.Term,
						NodeID:         fromID,
						ProposerNodeID: fromID,
						ProposerBootID: cur.localBootID(i),
						Term:           sr.Term,
					})
					if err != nil {
						continue
					}
					ns := cur.clone(fmt.Sprintf("AbortTransfer(%s, term=%d)", fromID, sr.Term))
					ns.tbl = nextTbl
					ns.replicas[i].plannedTransfer = false
					ns.replicas[i].transferTarget = ""
					enqueue(ns)
				}
			}

			if tc.wantViolation != "" {
				require.ErrorContains(t, foundViolation, tc.wantViolation)
				t.Logf("%s: expected violation found:\n%v", tc.name, foundViolation)
				return
			}
			require.NoError(t, foundViolation)
			require.False(t, truncated, "%s must exhaustively explore its entire bounded state space without silent truncation (cap=%d, explored=%d)", tc.name, tc.maxStates, explored)
			require.Empty(t, queue)
			require.Greater(t, explored, 500, "model checker should explore a rich state space")

			wantFired := []string{
				"Tick",
				"DeliverTable",
				"SendReport",
				"PromoteAppendBarrier",
				"StartRecoverTruncate",
				"FinishRecover",
				"Replicate",
				"AckPeer",
				"TogglePartition",
				"ShrinkInSync",
				"BeginExpand",
				"CommitExpandInSync",
				"AbortExpand",
				"ElectPrimary",
				"ConfirmTermBarrier",
				"ConfirmTermBarrier+waitLease",
				"PrepareTransfer",
				"ProposeTransfer",
				"CommitTransferPrimary",
				"AbortTransfer",
				"FollowerCommit",
			}
			if tc.maxLSN > 0 {
				wantFired = append(wantFired,
					"ClientWrite",
					"ClientWrite+partitioned",
					"Commit",
					"BeginExpand+lagging",
					"ConfirmTermBarrier+data",
					"ConfirmTermBarrier+waitLease+data",
				)
			}
			if tc.maxBoot > 1 {
				wantFired = append(wantFired, "Crash", "RegisterNode")
			}
			if tc.rf >= 3 {
				wantFired = append(wantFired, "ElectPrimary+nonShrinking")
			}
			names := make([]string, 0, len(fired))
			for name := range fired {
				names = append(names, name)
			}
			slices.Sort(names)
			var report strings.Builder
			for _, name := range names {
				fmt.Fprintf(&report, "\n  %-34s %d", name, fired[name])
			}
			t.Logf("%s: %d distinct states (cap %d), maxDepth=%d, actions fired:%s",
				tc.name, explored, tc.maxStates, maxDepth, report.String())
			for _, name := range wantFired {
				require.Greater(t, fired[name], 0, "%s never fired %s inside the bounds", tc.name, name)
			}
		})
	}
}

// TestTableApplyRandomCommandInvariants drives cluster.Table.Apply with 50
// seeds x 400 randomized valid and adversarial commands (20,000 steps total)
// and verifies after EVERY command that:
//   - rejected commands leave the prior Table byte-for-byte unmodified
//   - accepted commands advance Version by 1, preserve ValidateInvariants(),
//     preserve monotonic Epoch/Term/MinCommittedTerm, satisfy command-specific
//     semantic post-conditions (mandatory proposer/boot/term checks, explicit
//     NewInSync rules, and Force operator escapes), never resurrect a Removed
//     node without Force, and round-trip identically through
//     MarshalBinary/DecodeTable
//   - every exercised command type produces both acceptances and rejections.
func TestTableApplyRandomCommandInvariants(t *testing.T) {
	nodeIDs := []string{"n1", "n2", "n3", "n4"}
	totalAcceptedByType := map[cluster.CommandType]int{}
	totalRejectedByType := map[cluster.CommandType]int{}

	for seed := uint64(1); seed <= 50; seed++ {
		rng := sim.NewRand(seed*31337 + 7)
		rf := 2
		if seed%2 == 0 {
			rf = 3
		}
		initNodes := make([]cluster.NodeRow, len(nodeIDs))
		for i, id := range nodeIDs {
			initNodes[i] = cluster.NodeRow{
				ID:     id,
				Addr:   id + ":9000",
				AZ:     fmt.Sprintf("az-%d", i%3),
				BootID: fmt.Sprintf("%s-b1", id),
				Voter:  i < 3,
			}
		}
		tbl, err := cluster.NewTable().Apply(cluster.Command{
			Type:                cluster.CmdInit,
			Nodes:               initNodes,
			RF:                  rf,
			NumRunShards:        2,
			NumIdemShards:       1,
			InitialEpochStartMS: 1_000_000,
		})
		require.NoError(t, err)
		require.NoError(t, tbl.ValidateInvariants())

		bootGen := map[string]int{"n1": 1, "n2": 1, "n3": 1, "n4": 1}
		leaderNowMS := int64(2_000_000)
		accepted := 0
		rejected := 0

		for step := range 400 {
			prevBytes, err := tbl.MarshalBinary()
			require.NoError(t, err)

			allShards := append(slices.Clone(tbl.RunShardIDs), tbl.IdemShardIDs...)
			sid := allShards[rng.IntN(len(allShards))]
			sr, _ := tbl.Shard(sid)
			randNode := nodeIDs[rng.IntN(len(nodeIDs))]

			// Mix ~60% well-formed commands and ~40% adversarial/stale commands
			// covering stale ExpectedTerm < sr.Term, wrong/missing ProposerNodeID/
			// ProposerBootID, wrong ExpectedEpoch, wrong CandidateBootID, and Force escapes.
			adversarial := rng.IntN(100) < 40
			expEpoch := sr.Epoch
			expTerm := sr.Term
			if adversarial {
				switch rng.IntN(5) {
				case 0:
					if sr.Epoch > 0 {
						expEpoch = sr.Epoch - 1
					} else {
						expEpoch = sr.Epoch + 1
					}
				case 1:
					expEpoch = sr.Epoch + 1
				case 2:
					if sr.Term > 1 {
						expTerm = sr.Term - 1 // stale ExpectedTerm < sr.Term
					} else {
						expTerm = 0
					}
				case 3:
					expTerm = sr.Term + 1
				}
			}

			var cmd cluster.Command
			switch rng.IntN(12) {
			case 0: // CmdRegisterNode (reboot or attempted resurrection of removed node)
				bootGen[randNode]++
				bootID := fmt.Sprintf("%s-b%d", randNode, bootGen[randNode])
				if adversarial && rng.IntN(3) == 0 {
					if prev := tbl.Nodes[randNode].PrevBootID; prev != "" {
						bootID = prev // retired boot ID must be rejected
					} else {
						bootID = "" // empty boot ID must be rejected
					}
				}
				cmd = cluster.Command{
					Type: cluster.CmdRegisterNode,
					Node: cluster.NodeRow{
						ID:     randNode,
						Addr:   randNode + ":9000",
						AZ:     "az-0",
						BootID: bootID,
					},
					Force: !adversarial && rng.IntN(4) == 0,
				}
			case 1: // CmdElectPrimary (including explicit NewInSync and Force escape)
				cand := sr.InSync[rng.IntN(len(sr.InSync))]
				candBoot := tbl.Nodes[cand].BootID
				candTerm := sr.Term
				forceElect := !adversarial && rng.IntN(8) == 0
				allowDataLoss := false
				if forceElect {
					cand = sr.Replicas[rng.IntN(len(sr.Replicas))]
					candBoot = tbl.Nodes[cand].BootID
					allowDataLoss = rng.IntN(2) == 0
				}
				newInSync := []string{cand}
				if !forceElect && rng.IntN(2) == 0 {
					for _, m := range sr.InSync {
						if m != cand && m != sr.Primary {
							newInSync = append(newInSync, m)
						}
					}
				}
				if adversarial {
					switch rng.IntN(6) {
					case 0:
						candBoot = "stale-boot"
					case 1:
						if sr.MinCommittedTerm > 0 {
							candTerm = sr.MinCommittedTerm - 1
						}
					case 2:
						cand = randNode
						candBoot = tbl.Nodes[cand].BootID
						newInSync = []string{cand}
					case 3:
						newInSync = []string{randNode} // may exclude cand or include non-ISR
					case 4:
						newInSync = []string{cand, cand} // duplicate member
					case 5:
						// Force elect an arbitrary replica without AllowDataLoss.
						cand = sr.Replicas[rng.IntN(len(sr.Replicas))]
						candBoot = tbl.Nodes[cand].BootID
						newInSync = []string{cand}
						forceElect = true
						allowDataLoss = false
					}
				}
				cmd = cluster.Command{
					Type:                 cluster.CmdElectPrimary,
					ShardID:              sid,
					ExpectedEpoch:        expEpoch,
					ExpectedTerm:         expTerm,
					NodeID:               cand,
					CandidateBootID:      candBoot,
					CandidateTerm:        candTerm,
					AuthoritativeRestart: rng.IntN(4) == 0,
					NewInSync:            newInSync,
					Force:                forceElect,
					AllowDataLoss:        allowDataLoss,
				}
			case 2: // CmdConfirmTermBarrier
				pNode := sr.Primary
				pBoot := sr.PrimaryBootID
				term := sr.Term
				if adversarial {
					switch rng.IntN(5) {
					case 0:
						pNode = ""
					case 1:
						pNode = randNode
					case 2:
						pBoot = ""
					case 3:
						pBoot = "wrong-boot"
					case 4:
						term = sr.Term + 1
					}
				}
				cmd = cluster.Command{
					Type:           cluster.CmdConfirmTermBarrier,
					ShardID:        sid,
					ExpectedEpoch:  expEpoch,
					ExpectedTerm:   expTerm,
					NodeID:         pNode,
					ProposerNodeID: pNode,
					ProposerBootID: pBoot,
					Term:           term,
				}
			case 3: // CmdTransferPrimary
				from := sr.Primary
				proposer := sr.Primary
				proposerBoot := sr.PrimaryBootID
				to := sr.InSync[rng.IntN(len(sr.InSync))]
				for _, m := range sr.InSync {
					if m != from {
						to = m
						break
					}
				}
				candBoot := tbl.Nodes[to].BootID
				if adversarial {
					switch rng.IntN(6) {
					case 0:
						proposer = ""
					case 1:
						proposer = randNode
					case 2:
						proposerBoot = ""
					case 3:
						proposerBoot = "wrong-proposer-boot"
					case 4:
						candBoot = "wrong-target-boot"
					case 5:
						to = randNode
						candBoot = tbl.Nodes[to].BootID
					}
				}
				cmd = cluster.Command{
					Type:            cluster.CmdTransferPrimary,
					ShardID:         sid,
					ExpectedEpoch:   expEpoch,
					ExpectedTerm:    expTerm,
					ProposerNodeID:  proposer,
					ProposerBootID:  proposerBoot,
					FromNode:        from,
					ToNode:          to,
					CandidateBootID: candBoot,
				}
			case 4: // CmdShrinkInSync (primary-owned + Force operator escape)
				target := sr.InSync[rng.IntN(len(sr.InSync))]
				for _, m := range sr.InSync {
					if m != sr.Primary {
						target = m
						break
					}
				}
				proposer := sr.Primary
				proposerBoot := sr.PrimaryBootID
				forceShrink := !adversarial && rng.IntN(5) == 0
				if forceShrink {
					proposer = ""
					proposerBoot = ""
				}
				if adversarial {
					switch rng.IntN(5) {
					case 0:
						proposer = ""
					case 1:
						proposer = randNode
					case 2:
						proposerBoot = ""
					case 3:
						proposerBoot = "wrong-shrink-boot"
					case 4:
						target = sr.Primary // cannot shrink primary even with Force
						forceShrink = rng.IntN(2) == 0
					}
				}
				cmd = cluster.Command{
					Type:           cluster.CmdShrinkInSync,
					ShardID:        sid,
					ExpectedEpoch:  expEpoch,
					ExpectedTerm:   expTerm,
					ProposerNodeID: proposer,
					ProposerBootID: proposerBoot,
					NodeID:         target,
					Force:          forceShrink,
				}
			case 5: // CmdExpandInSync
				target := sr.Replicas[rng.IntN(len(sr.Replicas))]
				if !adversarial && len(sr.Expanding) > 0 {
					target = sr.Expanding[rng.IntN(len(sr.Expanding))]
				} else {
					for _, m := range sr.Replicas {
						if !slices.Contains(sr.InSync, m) {
							target = m
							break
						}
					}
				}
				proposer := sr.Primary
				proposerBoot := sr.PrimaryBootID
				candBoot := tbl.Nodes[target].BootID
				if adversarial {
					switch rng.IntN(6) {
					case 0:
						candBoot = ""
					case 1:
						candBoot = "stale-expand-boot"
					case 2:
						proposer = ""
					case 3:
						proposer = randNode
					case 4:
						proposerBoot = ""
					case 5:
						proposerBoot = "wrong-expand-boot"
					}
				}
				cmd = cluster.Command{
					Type:            cluster.CmdExpandInSync,
					ShardID:         sid,
					ExpectedEpoch:   expEpoch,
					ExpectedTerm:    expTerm,
					ProposerNodeID:  proposer,
					ProposerBootID:  proposerBoot,
					CandidateBootID: candBoot,
					NodeID:          target,
				}
			case 6: // CmdAddReplica
				target := randNode
				if !adversarial {
					for _, n := range nodeIDs {
						if !slices.Contains(sr.Replicas, n) {
							target = n
							break
						}
					}
				}
				cmd = cluster.Command{
					Type:          cluster.CmdAddReplica,
					ShardID:       sid,
					ExpectedEpoch: expEpoch,
					NodeID:        target,
				}
			case 7: // CmdRemoveReplica
				target := sr.Replicas[rng.IntN(len(sr.Replicas))]
				if !adversarial {
					for _, m := range sr.Replicas {
						if !slices.Contains(sr.InSync, m) && m != sr.Primary {
							target = m
							break
						}
					}
				}
				cmd = cluster.Command{
					Type:          cluster.CmdRemoveReplica,
					ShardID:       sid,
					ExpectedEpoch: expEpoch,
					NodeID:        target,
				}
			case 8: // CmdSetNodeDegraded / CmdRemoveNode
				if rng.IntN(2) == 0 {
					deg := rng.IntN(2) == 0
					drain := rng.IntN(3) == 0
					cmd = cluster.Command{
						Type:     cluster.CmdSetNodeDegraded,
						NodeID:   randNode,
						Degraded: &deg,
						Drain:    &drain,
					}
					if adversarial && rng.IntN(2) == 0 {
						cmd.Degraded = nil
						cmd.Drain = nil
					}
				} else {
					cmd = cluster.Command{
						Type:   cluster.CmdRemoveNode,
						NodeID: randNode,
						Force:  !adversarial && rng.IntN(5) == 0,
					}
				}
			case 9: // CmdAddEpoch
				leaderNowMS += 100_000
				startMS := leaderNowMS + cluster.MinEpochLeadMS
				if adversarial {
					startMS = leaderNowMS + 1000 // violates MinEpochLeadMS
				}
				cmd = cluster.Command{
					Type:        cluster.CmdAddEpoch,
					LeaderNowMS: leaderNowMS,
					StartMS:     startMS,
					EpochShards: []cluster.WeightedShard{{ShardID: tbl.RunShardIDs[0], Weight: 100}},
				}
			case 10: // CmdBeginExpand
				target := sr.Replicas[rng.IntN(len(sr.Replicas))]
				for _, m := range sr.Replicas {
					if !slices.Contains(sr.InSync, m) && !slices.Contains(sr.Expanding, m) {
						target = m
						break
					}
				}
				proposer := sr.Primary
				proposerBoot := sr.PrimaryBootID
				candBoot := tbl.Nodes[target].BootID
				if adversarial {
					switch rng.IntN(4) {
					case 0:
						candBoot = "stale-begin-boot"
					case 1:
						proposer = randNode
					case 2:
						proposerBoot = ""
					case 3:
						proposerBoot = "wrong-begin-boot"
					}
				}
				cmd = cluster.Command{
					Type:            cluster.CmdBeginExpand,
					ShardID:         sid,
					ExpectedEpoch:   expEpoch,
					ExpectedTerm:    expTerm,
					ProposerNodeID:  proposer,
					ProposerBootID:  proposerBoot,
					CandidateBootID: candBoot,
					NodeID:          target,
				}
			case 11: // CmdAbortExpand
				target := sr.Replicas[rng.IntN(len(sr.Replicas))]
				if !adversarial && len(sr.Expanding) > 0 {
					target = sr.Expanding[rng.IntN(len(sr.Expanding))]
				}
				proposer := sr.Primary
				proposerBoot := sr.PrimaryBootID
				if adversarial {
					switch rng.IntN(3) {
					case 0:
						proposer = ""
					case 1:
						proposer = randNode
					case 2:
						proposerBoot = "wrong-abort-boot"
					}
				}
				cmd = cluster.Command{
					Type:           cluster.CmdAbortExpand,
					ShardID:        sid,
					ExpectedEpoch:  expEpoch,
					ExpectedTerm:   expTerm,
					ProposerNodeID: proposer,
					ProposerBootID: proposerBoot,
					NodeID:         target,
				}
			}

			nextTbl, applyErr := tbl.Apply(cmd)
			if applyErr != nil {
				rejected++
				totalRejectedByType[cmd.Type]++
				afterBytes, mErr := tbl.MarshalBinary()
				require.NoError(t, mErr)
				require.Equal(t, prevBytes, afterBytes, "seed %d step %d: rejected %s mutated receiver table", seed, step, cmd.Type)
				continue
			}

			accepted++
			totalAcceptedByType[cmd.Type]++
			require.NoError(t, nextTbl.ValidateInvariants(), "seed %d step %d after %s", seed, step, cmd.Type)
			require.Equal(t, tbl.Version+1, nextTbl.Version, "seed %d step %d: Version must increment by 1", seed, step)

			// Verify monotonic shard invariants across every shard.
			for id, prevS := range tbl.Shards {
				nextS, ok := nextTbl.Shards[id]
				require.True(t, ok, "seed %d step %d: shard %d disappeared", seed, step, id)
				require.GreaterOrEqual(t, nextS.Epoch, prevS.Epoch)
				require.GreaterOrEqual(t, nextS.Term, prevS.Term)
				if cmd.Type == cluster.CmdElectPrimary && cmd.Force && cmd.AllowDataLoss && id == cmd.ShardID {
					require.Equal(t, uint64(0), nextS.MinCommittedTerm)
					require.Equal(t, []string{cmd.NodeID}, nextS.PreBarrierInSync)
				} else {
					require.GreaterOrEqual(t, nextS.MinCommittedTerm, prevS.MinCommittedTerm)
				}
			}

			// Assert command-specific semantic post-conditions on every accepted mutation.
			switch cmd.Type {
			case cluster.CmdRegisterNode:
				if !cmd.Force {
					if prevNode, had := tbl.Nodes[cmd.Node.ID]; had && prevNode.Removed {
						t.Fatalf("seed %d step %d: removed node %s resurrected without Force", seed, step, cmd.Node.ID)
					}
				}
				require.Equal(t, cmd.Node.BootID, nextTbl.Nodes[cmd.Node.ID].BootID)

			case cluster.CmdShrinkInSync:
				nextS := nextTbl.Shards[cmd.ShardID]
				require.Equal(t, sr.Epoch, cmd.ExpectedEpoch)
				require.Equal(t, sr.Epoch+1, nextS.Epoch)
				require.Equal(t, sr.Term, nextS.Term)
				require.NotEqual(t, sr.Primary, cmd.NodeID)
				require.Contains(t, sr.InSync, cmd.NodeID)
				require.NotContains(t, nextS.InSync, cmd.NodeID)
				require.Equal(t, len(sr.InSync)-1, len(nextS.InSync))
				require.GreaterOrEqual(t, len(nextS.InSync), 1)
				if !cmd.Force {
					require.Equal(t, sr.Primary, cmd.ProposerNodeID)
					require.NotEmpty(t, cmd.ProposerBootID)
					require.Equal(t, sr.PrimaryBootID, cmd.ProposerBootID)
					require.Equal(t, sr.Term, cmd.ExpectedTerm)
					require.True(t, tbl.IsPrimaryBootCurrent(cmd.ShardID))
				}

			case cluster.CmdBeginExpand:
				nextS := nextTbl.Shards[cmd.ShardID]
				priorTarget := tbl.Nodes[cmd.NodeID]
				require.Equal(t, sr.Epoch, cmd.ExpectedEpoch)
				require.Equal(t, sr.Term, cmd.ExpectedTerm)
				require.Equal(t, sr.Primary, cmd.ProposerNodeID)
				require.NotEmpty(t, cmd.ProposerBootID)
				require.Equal(t, sr.PrimaryBootID, cmd.ProposerBootID)
				require.True(t, tbl.IsPrimaryBootCurrent(cmd.ShardID))
				require.Equal(t, sr.Term, sr.MinCommittedTerm)
				require.False(t, priorTarget.Removed || priorTarget.Degraded || priorTarget.Drain)
				require.Equal(t, priorTarget.BootID, cmd.CandidateBootID)
				require.NotContains(t, sr.InSync, cmd.NodeID)
				require.NotContains(t, sr.Expanding, cmd.NodeID)
				require.Contains(t, nextS.Expanding, cmd.NodeID)
				require.Equal(t, sr.Epoch+1, nextS.Epoch)

			case cluster.CmdAbortExpand:
				nextS := nextTbl.Shards[cmd.ShardID]
				require.Equal(t, sr.Epoch, cmd.ExpectedEpoch)
				require.Equal(t, sr.Term, cmd.ExpectedTerm)
				require.Equal(t, sr.Primary, cmd.ProposerNodeID)
				require.NotEmpty(t, cmd.ProposerBootID)
				require.Equal(t, sr.PrimaryBootID, cmd.ProposerBootID)
				require.True(t, tbl.IsPrimaryBootCurrent(cmd.ShardID))
				require.Contains(t, sr.Expanding, cmd.NodeID)
				require.NotContains(t, nextS.Expanding, cmd.NodeID)
				require.Equal(t, sr.Epoch+1, nextS.Epoch)

			case cluster.CmdExpandInSync:
				nextS := nextTbl.Shards[cmd.ShardID]
				priorTarget := tbl.Nodes[cmd.NodeID]
				require.Equal(t, sr.Epoch, cmd.ExpectedEpoch)
				require.Equal(t, sr.Term, cmd.ExpectedTerm)
				require.Equal(t, sr.Primary, cmd.ProposerNodeID)
				require.NotEmpty(t, cmd.ProposerBootID)
				require.Equal(t, sr.PrimaryBootID, cmd.ProposerBootID)
				require.True(t, tbl.IsPrimaryBootCurrent(cmd.ShardID))
				require.Equal(t, sr.Term, sr.MinCommittedTerm)
				require.False(t, priorTarget.Removed || priorTarget.Degraded || priorTarget.Drain)
				require.NotEmpty(t, cmd.CandidateBootID)
				require.Equal(t, priorTarget.BootID, cmd.CandidateBootID)
				require.NotContains(t, sr.InSync, cmd.NodeID)
				require.Contains(t, sr.Expanding, cmd.NodeID)
				require.NotContains(t, nextS.Expanding, cmd.NodeID)
				require.Contains(t, nextS.InSync, cmd.NodeID)
				require.Equal(t, sr.Epoch+1, nextS.Epoch)

			case cluster.CmdConfirmTermBarrier:
				nextS := nextTbl.Shards[cmd.ShardID]
				require.Equal(t, sr.Epoch, cmd.ExpectedEpoch)
				require.Equal(t, sr.Term, cmd.ExpectedTerm)
				require.Equal(t, sr.Term, cmd.Term)
				require.Equal(t, sr.Primary, cmd.ProposerNodeID)
				require.NotEmpty(t, cmd.ProposerBootID)
				require.Equal(t, sr.PrimaryBootID, cmd.ProposerBootID)
				require.False(t, tbl.Nodes[sr.Primary].Removed)
				require.Equal(t, sr.Term, nextS.MinCommittedTerm)
				require.Empty(t, nextS.PreBarrierInSync)
				require.False(t, nextS.WaitLeaseBeforeOpen)
				require.Equal(t, sr.Epoch+1, nextS.Epoch)

			case cluster.CmdTransferPrimary:
				nextS := nextTbl.Shards[cmd.ShardID]
				priorTo := tbl.Nodes[cmd.ToNode]
				require.Equal(t, sr.Epoch, cmd.ExpectedEpoch)
				require.Equal(t, sr.Term, cmd.ExpectedTerm)
				require.Equal(t, sr.Primary, cmd.ProposerNodeID)
				require.NotEmpty(t, cmd.ProposerBootID)
				require.Equal(t, sr.PrimaryBootID, cmd.ProposerBootID)
				require.Equal(t, sr.Term, sr.MinCommittedTerm)
				require.False(t, priorTo.Removed || priorTo.Degraded || priorTo.Drain)
				require.NotEmpty(t, cmd.CandidateBootID)
				require.Equal(t, priorTo.BootID, cmd.CandidateBootID)
				require.Contains(t, sr.InSync, cmd.ToNode)
				require.Equal(t, cmd.ToNode, nextS.Primary)
				require.Equal(t, sr.Term+1, nextS.Term)
				require.Equal(t, sr.Epoch+1, nextS.Epoch)
				require.False(t, nextS.WaitLeaseBeforeOpen)
				require.Equal(t, sr.InSync, nextS.InSync)

			case cluster.CmdElectPrimary:
				nextS := nextTbl.Shards[cmd.ShardID]
				priorCand := tbl.Nodes[cmd.NodeID]
				require.Equal(t, sr.Epoch, cmd.ExpectedEpoch)
				require.False(t, priorCand.Removed)
				require.Contains(t, sr.Replicas, cmd.NodeID)
				require.Equal(t, cmd.NodeID, nextS.Primary)
				require.Equal(t, sr.Term+1, nextS.Term)
				require.Equal(t, sr.Epoch+1, nextS.Epoch)
				require.Contains(t, nextS.InSync, cmd.NodeID)
				if cmd.Force {
					require.True(t, nextS.WaitLeaseBeforeOpen)
					if !cmd.AllowDataLoss {
						inSafeSet := slices.Contains(sr.InSync, cmd.NodeID) || slices.Contains(sr.PreBarrierInSync, cmd.NodeID)
						require.True(t, inSafeSet, "Force CmdElectPrimary without AllowDataLoss elected non-ISR/non-PreBarrier candidate %s", cmd.NodeID)
					}
				} else {
					require.GreaterOrEqual(t, cmd.CandidateTerm, sr.MinCommittedTerm)
					validCand := slices.Contains(sr.InSync, cmd.NodeID) ||
						(cmd.AuthoritativeRestart && sr.MinCommittedTerm < sr.Term && slices.Contains(sr.PreBarrierInSync, cmd.NodeID))
					require.True(t, validCand, "non-force CmdElectPrimary elected ineligible candidate %s", cmd.NodeID)
					for _, m := range nextS.InSync {
						inPrior := slices.Contains(sr.InSync, m) || (cmd.AuthoritativeRestart && m == cmd.NodeID)
						require.True(t, inPrior, "non-force CmdElectPrimary introduced non-ISR member %s", m)
					}
				}
			}

			// Verify deterministic serialization round-trip equality.
			enc, err := nextTbl.MarshalBinary()
			require.NoError(t, err)
			dec, err := cluster.DecodeTable(enc)
			require.NoError(t, err)
			require.NoError(t, dec.ValidateInvariants())
			reEnc, err := dec.MarshalBinary()
			require.NoError(t, err)
			require.Equal(t, enc, reEnc, "seed %d step %d: DecodeTable(enc) must match nextTbl byte-for-byte", seed, step)

			tbl = nextTbl
		}
		require.Greater(t, accepted, 20, "seed %d: expected meaningful accepted command coverage", seed)
		require.Greater(t, rejected, 20, "seed %d: expected meaningful rejected command coverage", seed)
	}

	// Verify every exercised command type had both acceptances and rejections.
	for _, ct := range []cluster.CommandType{
		cluster.CmdRegisterNode,
		cluster.CmdElectPrimary,
		cluster.CmdConfirmTermBarrier,
		cluster.CmdTransferPrimary,
		cluster.CmdShrinkInSync,
		cluster.CmdBeginExpand,
		cluster.CmdAbortExpand,
		cluster.CmdExpandInSync,
		cluster.CmdAddReplica,
		cluster.CmdRemoveReplica,
		cluster.CmdSetNodeDegraded,
		cluster.CmdRemoveNode,
		cluster.CmdAddEpoch,
	} {
		require.Greater(t, totalAcceptedByType[ct], 0, "command %s had zero acceptances across randomized run", ct)
		require.Greater(t, totalRejectedByType[ct], 0, "command %s had zero rejections across randomized run", ct)
	}
}
