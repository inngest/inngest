package raftcoord

import (
	"cmp"
	"context"
	"crypto/rand"
	"errors"
	"fmt"
	"maps"
	"slices"
	"strings"
	"sync"
	"time"

	"github.com/hashicorp/raft"
	"github.com/inngest/inngest/pkg/constraintapi/cluster"
)

// RecoverPlan is what Recover changes.
type RecoverPlan struct {
	// Node is the node that Recover runs on.  it becomes the only Raft
	// voter, and the primary and the only in-sync member of every shard.
	Node string
	// Shards has every shard of the table with its primary before the
	// change.
	Shards []RecoverShard `json:",omitempty"`
	// Nodes is every other node in the table and every other Raft server,
	// sorted by ID.  the recovery drops each one.  a write that they
	// accepted without Node is lost.
	Nodes []RecoverNode `json:",omitempty"`
	// Removed is the sorted names of the nodes that leave the table.  each
	// one that still runs stops when it next reports.
	Removed []string `json:",omitempty"`
	// Stage is how far Recover got.
	Stage RecoverStage `json:",omitempty"`
}

// RecoverShard is one shard in a RecoverPlan.
type RecoverShard struct {
	Shard int
	// Primary is the primary before the change.  it is empty when the shard
	// had none.
	Primary string `json:",omitempty"`
}

// RecoverNode is one node that Recover drops, with the proof that it does
// not run.  without that proof a voter can keep a leader of its own after
// the recovery, and the cluster then has two leaders.  a node with no vote
// can stay open as the primary of a shard that Node also serves.
type RecoverNode struct {
	ID string
	// Addr is the cluster transport address of the node.
	Addr string `json:",omitempty"`
	// Voter is true when the node has a vote in the Raft membership that
	// the recovery starts from.
	Voter bool `json:",omitempty"`
	// Proof is empty when no proof was found.
	Proof RecoverProof `json:",omitempty"`
	// Blocker is why the node stops the recovery.  it is empty when Proof
	// is set.
	Blocker string `json:",omitempty"`
}

// RecoverProof is why a dropped node does not run after a recovery.
type RecoverProof string

const (
	// ProofFence means the node answers under its own ID and knows no
	// leader.  Recover sends it a RetireRequest before Raft changes.  a dry
	// run shows this proof and sends nothing.
	ProofFence RecoverProof = "fence"
	// ProofFenced means the node stopped its Raft and its cluster.Node on a
	// RetireRequest.
	ProofFenced RecoverProof = "fenced"
	// ProofForced means the operator named the node in
	// RecoverOptions.ForceDead and nothing else proves that it stopped.
	ProofForced RecoverProof = "forced"
)

// RecoverStage is how far a recovery got.
type RecoverStage string

const (
	// RecoverUnchanged means Raft and the table on the node did not change.
	// it is the stage of a dry run and of a refusal.  a node that got a
	// RetireRequest stays stopped.
	RecoverUnchanged RecoverStage = ""
	// RecoverRaftRestarted means the node stopped Raft to start it again
	// with itself as the only voter, and the Recover command did not
	// apply.  a retry on the node applies the command.  when the restart
	// failed, the node has no Raft until its process restarts.
	RecoverRaftRestarted RecoverStage = "raft_restarted"
	// RecoverDone means Raft has the node as the only voter and the
	// Recover command applied.
	RecoverDone RecoverStage = "recovered"
)

// RecoverOptions selects what Recover does.
type RecoverOptions struct {
	// DryRun returns the plan and changes nothing.  it sends no
	// RetireRequest.
	DryRun bool
	// ForceDead is the IDs of the dropped nodes that the operator stopped.
	// it is the proof when the node cannot be reached at its cluster
	// address.  a node that answers and knows a leader still stops the
	// recovery.
	ForceDead []string
	// Local checks that this node can be the only copy of every shard of
	// the table that the recovery starts from.  nil checks nothing.  a node
	// passes (*cluster.Node).RecoverCheck.
	Local func(*cluster.Table) error
}

// Recover makes this node the only Raft voter and the source of every shard.
// an operator runs it on one node after Raft lost the voters it needs to
// elect a leader.  it refuses when this node knows a leader, when a node it
// can reach knows a leader, when the table that Raft starts from fails
// cluster.PlanRecover or opts.Local, and when a dropped node has no proof
// that it stopped.  with opts.DryRun it then returns the plan.  otherwise it
// stops every node with ProofFence, and only then changes Raft.  a node that
// is already the only voter skips the Raft change and applies only the
// table command.  the error wraps cluster.ErrRejected for a refusal.
func (c *Coordinator) Recover(ctx context.Context, opts RecoverOptions) (RecoverPlan, error) {
	plan, err := c.runRecover(ctx, opts)
	c.metrics.events.Inc(evRecoveries, recoverStage(plan.Stage), recoverResult(err, opts.DryRun))
	return plan, err
}

// runRecover is the body of Recover.
func (c *Coordinator) runRecover(ctx context.Context, opts RecoverOptions) (RecoverPlan, error) {
	c.raftMu.Lock()
	defer c.raftMu.Unlock()
	ctx, cancel := context.WithCancel(ctx)
	defer cancel()
	defer context.AfterFunc(c.ctx, cancel)()
	plan := RecoverPlan{
		Node: c.cfg.ID,
	}
	if err := c.ctx.Err(); err != nil {
		return plan, unavailable(err)
	}

	table, servers, err := c.predict()
	if err != nil {
		return plan, unavailable(err)
	}
	alone := len(servers) == 1 && string(servers[0].ID) == c.cfg.ID && servers[0].Suffrage == raft.Voter
	if alone {
		plan.Stage = RecoverRaftRestarted
	}
	for i, row := range table.Shards {
		plan.Shards = append(plan.Shards, RecoverShard{
			Shard:   i,
			Primary: row.Primary,
		})
	}
	for _, n := range slices.Sorted(maps.Keys(table.Nodes)) {
		if n != c.cfg.ID {
			plan.Removed = append(plan.Removed, n)
		}
	}
	if err := c.checkLocal(table, alone, opts.Local); err != nil {
		return plan, err
	}
	if err := c.checkOthers(ctx, &plan, table, servers, opts.ForceDead); err != nil {
		return plan, err
	}
	if opts.DryRun {
		return plan, nil
	}

	if err := c.fence(ctx, &plan); err != nil {
		return plan, err
	}
	// a voter can change the log of this node until the fence stops it, so
	// the checks run again on what the stores have now.  a node that came
	// into the table or into Raft since the plan has no proof that it
	// stopped.
	table, now, err := c.predict()
	if err != nil {
		return plan, unavailable(err)
	}
	if !slices.Equal(nodeIDs(plan.Nodes), otherIDs(c.cfg.ID, table, now)) {
		return plan, fmt.Errorf("%w: the Raft membership or the table changed during the recovery", cluster.ErrRejected)
	}
	if err := c.checkLocal(table, alone, opts.Local); err != nil {
		return plan, err
	}
	if err := ctx.Err(); err != nil {
		return plan, unavailable(err)
	}

	// from here the steps do not use the caller's ctx.  a stop between the
	// Raft restart and the table command leaves Raft with this node alone
	// and the table unchanged, and the operator must run Recover again.
	ctx, cancelRun := context.WithTimeout(c.ctx, applyTimeout)
	defer cancelRun()
	if !alone {
		plan.Stage = RecoverRaftRestarted
		if err := c.restartAlone(); err != nil {
			return plan, fmt.Errorf("raftcoord: restart Raft: %w", err)
		}
	}
	for c.raft().State() != raft.Leader {
		select {
		case <-ctx.Done():
			return plan, unavailable(ctx.Err())
		case <-time.After(10 * time.Millisecond):
		}
	}
	if hook := c.cfg.beforeRecoverCommand; hook != nil {
		if err := hook(); err != nil {
			return plan, err
		}
	}
	if err := c.apply(ctx, cluster.Recover{
		Node: c.cfg.ID,
	}); err != nil {
		return plan, err
	}
	plan.Stage = RecoverDone
	return plan, nil
}

// checkLocal returns an error that wraps cluster.ErrRejected when this node
// knows a leader and is not the only voter, when table does not take the
// Recover command for this node, or when local refuses table.
func (c *Coordinator) checkLocal(table *cluster.Table, alone bool, local func(*cluster.Table) error) error {
	if id := c.Leader(); id != "" && !alone {
		return fmt.Errorf("%w: node %q knows the Raft leader %q", cluster.ErrRejected, c.cfg.ID, id)
	}
	if _, err := cluster.PlanRecover(table, c.cfg.ID); err != nil {
		return err
	}
	if local != nil {
		return local(table)
	}
	return nil
}

// predict returns the table and the Raft membership that raft.RecoverCluster
// makes from the stores of this node.  like RecoverCluster it replays the
// newest snapshot and every entry in the log, also an entry that Raft has
// not committed.  the applied table can miss such an entry, and a check on
// it then passes for a recovery that fails after Raft changed.
func (c *Coordinator) predict() (*cluster.Table, []raft.Server, error) {
	scratch := &Coordinator{
		cfg:     Config{Protocols: c.cfg.Protocols},
		table:   &cluster.Table{},
		changed: make(chan struct{}),
		failed:  make(chan struct{}),
	}
	var servers []raft.Server
	snaps, err := c.snaps.List()
	if err != nil {
		return nil, nil, err
	}
	var from uint64
	for _, meta := range snaps {
		_, rc, err := c.snaps.Open(meta.ID)
		if err != nil {
			continue
		}
		if err := (*fsm)(scratch).Restore(rc); err != nil {
			continue
		}
		if err := scratch.Err(); err != nil {
			return nil, nil, err
		}
		from = meta.Index
		servers = meta.Configuration.Servers
		break
	}
	if len(snaps) > 0 && from == 0 {
		if err := scratch.Err(); err != nil {
			return nil, nil, err
		}
		return nil, nil, errors.New("no snapshot of this node can be read")
	}
	last, err := c.logs.LastIndex()
	if err != nil {
		return nil, nil, err
	}
	for i := from + 1; i <= last; i++ {
		var entry raft.Log
		if err := c.logs.GetLog(i, &entry); err != nil {
			return nil, nil, err
		}
		switch entry.Type {
		case raft.LogCommand:
			_ = (*fsm)(scratch).Apply(&entry)
			if err := scratch.Err(); err != nil {
				return nil, nil, err
			}
		case raft.LogConfiguration:
			servers = raft.DecodeConfiguration(entry.Data).Servers
		}
	}
	return scratch.table, servers, nil
}

// voterIDs returns the sorted IDs of the voters in servers.
func voterIDs(servers []raft.Server) []string {
	var out []string
	for _, s := range servers {
		if s.Suffrage == raft.Voter {
			out = append(out, string(s.ID))
		}
	}
	slices.Sort(out)
	return out
}

// otherIDs returns the sorted IDs of every node in table and every server in
// servers, without self.
func otherIDs(self string, table *cluster.Table, servers []raft.Server) []string {
	var out []string
	for id := range table.Nodes {
		if id != self {
			out = append(out, id)
		}
	}
	for _, s := range servers {
		if id := string(s.ID); id != self && !slices.Contains(out, id) {
			out = append(out, id)
		}
	}
	slices.Sort(out)
	return out
}

// nodeIDs returns the IDs of nodes in their order.
func nodeIDs(nodes []RecoverNode) []string {
	out := make([]string, 0, len(nodes))
	for _, n := range nodes {
		out = append(out, n.ID)
	}
	return out
}

// answer is the result of one DiscoverRequest.
type answer struct {
	reply DiscoverReply
	err   error
}

// checkOthers asks every other node in the table and in the Raft membership
// whether it knows a Raft leader, and fills in the proof of each of them.  it
// returns an error that wraps cluster.ErrRejected when a node knows a leader
// or a node has no proof.  without these checks a recovery next to a
// partition that still has a leader makes two clusters.  a node with no vote
// that the checks skip can stay open as a primary next to this node.
func (c *Coordinator) checkOthers(ctx context.Context, plan *RecoverPlan, table *cluster.Table, servers []raft.Server, forceDead []string) error {
	c.mu.Lock()
	addrOf := func(id string) string {
		return cmp.Or(table.Nodes[id].Addr, c.addrs[raft.ServerID(id)])
	}
	var addrs []string
	add := func(addr string) {
		if addr != "" && addr != c.cfg.Addr && !slices.Contains(addrs, addr) {
			addrs = append(addrs, addr)
		}
	}
	for _, info := range table.Nodes {
		add(info.Addr)
	}
	for _, s := range servers {
		add(addrOf(string(s.ID)))
	}
	voters := voterIDs(servers)
	for _, id := range otherIDs(c.cfg.ID, table, servers) {
		plan.Nodes = append(plan.Nodes, RecoverNode{
			ID:    id,
			Addr:  addrOf(id),
			Voter: slices.Contains(voters, id),
		})
	}
	c.mu.Unlock()

	answers := c.askAll(ctx, addrs)
	var found []string
	for addr, a := range answers {
		if a.err == nil && a.reply.Leader != "" {
			found = append(found, fmt.Sprintf("node %q at %s knows the Raft leader %q", a.reply.ID, addr, a.reply.Leader))
		}
	}
	var blocked []string
	for i := range plan.Nodes {
		v := &plan.Nodes[i]
		a, asked := answers[v.Addr]
		switch {
		case v.Addr == c.cfg.Addr:
			v.Blocker = fmt.Sprintf("node %q answers at its address", c.cfg.ID)
		case !asked:
			v.Blocker = "its cluster address is not known"
		case a.err == nil && a.reply.Leader != "":
			v.Blocker = fmt.Sprintf("node %q at its address knows the Raft leader %q", a.reply.ID, a.reply.Leader)
			continue
		case a.err == nil && a.reply.ID == v.ID:
			v.Proof = ProofFence
		case a.err == nil:
			v.Blocker = fmt.Sprintf("node %q answers at its address", a.reply.ID)
		default:
			v.Blocker = "it does not answer: " + a.err.Error()
		}
		if v.Proof == "" && slices.Contains(forceDead, v.ID) {
			v.Proof = ProofForced
			v.Blocker = ""
		}
		if v.Proof == "" {
			blocked = append(blocked, v.ID)
		}
	}
	if len(found) > 0 {
		slices.Sort(found)
		return fmt.Errorf("%w: %s", cluster.ErrRejected, strings.Join(found, ", "))
	}
	if len(blocked) > 0 {
		return fmt.Errorf("%w: no proof that the nodes %s stopped.  confirm each stopped node with --force-dead", cluster.ErrRejected, strings.Join(blocked, ", "))
	}
	return nil
}

// askAll sends a DiscoverRequest to every address at the same time and
// returns each answer by address.
func (c *Coordinator) askAll(ctx context.Context, addrs []string) map[string]answer {
	ctx, cancel := context.WithTimeout(ctx, min(cmp.Or(c.cfg.HeartbeatTimeout, applyTimeout), applyTimeout))
	defer cancel()
	var mu sync.Mutex
	var wg sync.WaitGroup
	out := map[string]answer{}
	for _, addr := range addrs {
		wg.Add(1)
		go func() {
			defer wg.Done()
			r, err := c.ask(ctx, addr)
			mu.Lock()
			out[addr] = answer{
				reply: r,
				err:   err,
			}
			mu.Unlock()
		}()
	}
	wg.Wait()
	return out
}

// fence sends a RetireRequest to every node in the plan with ProofFence,
// one at a time.  it returns an error that wraps cluster.ErrRejected at the
// first node that does not acknowledge, and Raft on this node does not
// change then.  the nodes that acknowledged before stay stopped.  every call
// has a new random attempt ID, which this node confirms to a RetireCheck
// only until fence returns.
func (c *Coordinator) fence(ctx context.Context, plan *RecoverPlan) error {
	attempt := rand.Text()
	c.mu.Lock()
	c.fencing = attempt
	c.mu.Unlock()
	defer func() {
		c.mu.Lock()
		c.fencing = ""
		c.mu.Unlock()
	}()
	for i := range plan.Nodes {
		v := &plan.Nodes[i]
		if v.Proof != ProofFence {
			continue
		}
		fctx, cancel := context.WithTimeout(ctx, applyTimeout)
		err := c.send(fctx, v.Addr, RetireRequest{
			ID:      v.ID,
			By:      c.cfg.ID,
			Addr:    c.cfg.Addr,
			Attempt: attempt,
		})
		cancel()
		if err != nil {
			v.Proof = ""
			v.Blocker = "it did not retire: " + err.Error()
			return fmt.Errorf("%w: node %q did not retire: %v", cluster.ErrRejected, v.ID, err)
		}
		v.Proof = ProofFenced
	}
	return nil
}

// RetireRequest asks the node ID to stop its Raft and its node because the
// node By recovers without it.  before it stops anything, the node sends a
// RetireCheck with Attempt to Addr and refuses when By does not confirm.  it
// answers with one Reply after its Raft stopped.  a node that knows a Raft
// leader refuses.
type RetireRequest struct {
	ID string
	By string
	// Addr is the cluster transport address of By.
	Addr string
	// Attempt is the random ID of the recovery attempt on By.
	Attempt string
}

// RetireCheck asks a node whether its recovery attempt Attempt still sends
// RetireRequests.  the node answers with one Reply, which has StatusOK only
// when it does.
type RetireCheck struct {
	Attempt string
}

// retiredKey is the key in the Raft stable store that retire writes.  its
// value is the ID of the node that recovered without this node.
const retiredKey = "raftcoord_retired_by"

func (c *Coordinator) handleRetire(first cluster.Message, s cluster.Stream) {
	defer s.Close()
	err := c.retire(first.(RetireRequest))
	c.metrics.events.Inc(evRetires, statusOf(err), "")
	_ = s.Send(replyOf(err))
}

// handleRetireCheck confirms an attempt only while fence runs it.  a
// RetireRequest that arrives after its attempt ended then stops nothing.
func (c *Coordinator) handleRetireCheck(first cluster.Message, s cluster.Stream) {
	defer s.Close()
	req := first.(RetireCheck)
	c.mu.Lock()
	fencing := c.fencing
	c.mu.Unlock()
	var err error
	if fencing == "" || req.Attempt != fencing {
		err = fmt.Errorf("%w: node %q runs no recovery attempt %q", cluster.ErrRejected, c.cfg.ID, req.Attempt)
	}
	_ = s.Send(replyOf(err))
}

// retire stops Raft on this node and ends its context, as Close does, and
// publishes a table that has this node in Removed.  the cluster.Node on this
// coordinator then retires, and the process exits as a replaced node.
// without this a voter that the recovery drops can keep a leader with
// another dropped voter, and the cluster has two leaders.  a node with no
// vote stops as the primary of its shards.
//
// one race is left.  these events can occur.
//  1. node S sends a RetireRequest of attempt A to node V.
//  2. V sends a RetireCheck, and S confirms A.
//  3. the send on S reaches its time limit, or the operator's context
//     ends, before V answers.  attempt A ends with a refusal, and Raft on S
//     does not change.
//  4. V writes the marker and stops.
//
// the cost is one more stopped node after a refused recovery, the same as
// for a node that retired before a later node refused.  S and V cannot both
// stop this way, because raftMu on S refuses every RetireRequest while
// attempt A runs.
func (c *Coordinator) retire(req RetireRequest) error {
	if req.ID != c.cfg.ID {
		return fmt.Errorf("%w: this is node %q, not %q", cluster.ErrRejected, c.cfg.ID, req.ID)
	}
	// two recoveries can ask each other to retire.  waiting here lets both
	// requests time out and then stop both nodes when the locks are free.
	if !c.raftMu.TryLock() {
		return unavailable(errors.New("the node is busy with a Raft operation"))
	}
	defer c.raftMu.Unlock()
	if by, err := c.stable.Get([]byte(retiredKey)); err == nil && len(by) > 0 &&
		c.raft().State() == raft.Shutdown && c.ctx.Err() != nil {
		return nil
	}
	if id := c.Leader(); id != "" {
		return fmt.Errorf("%w: node %q knows the Raft leader %q", cluster.ErrRejected, c.cfg.ID, id)
	}
	// the request can arrive after the recovery that sent it ended.  without
	// this check a late request stops a node that a later recovery needs.
	ctx, cancel := context.WithTimeout(c.ctx, min(cmp.Or(c.cfg.HeartbeatTimeout, applyTimeout), applyTimeout))
	err := c.send(ctx, req.Addr, RetireCheck{
		Attempt: req.Attempt,
	})
	cancel()
	if err != nil {
		return fmt.Errorf("%w: node %q did not confirm the recovery attempt: %v", cluster.ErrRejected, req.By, err)
	}
	// New refuses a store with this marker.  without it this node restarts
	// on its store with its old ID, and with another retired voter it elects
	// a leader of the old membership next to node By.
	if err := c.stable.Set([]byte(retiredKey), []byte(req.By)); err != nil {
		return err
	}
	c.cancel()
	if err := c.raft().Shutdown().Error(); err != nil {
		return err
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	next := c.table.Clone()
	if next.Removed == nil {
		next.Removed = map[string]string{}
	}
	next.Removed[c.cfg.ID] = req.By
	delete(next.Nodes, c.cfg.ID)
	(*fsm)(c).publish(next)
	return nil
}

// restartAlone stops Raft and starts it again on the same stores with this
// node as the only voter.  Raft closes its transport when it stops, so the
// new Raft gets a new transport at the same address.  the caller has
// raftMu.  when the new Raft does not start, this node has no Raft until
// the process restarts.
func (c *Coordinator) restartAlone() error {
	if err := c.raft().Shutdown().Error(); err != nil {
		return err
	}
	newTransport := c.cfg.newRaftTransport
	if newTransport == nil {
		newTransport = func() (raft.Transport, error) {
			return tcpTransport(c.raftAddr, c.conf.LogOutput, c.cfg)
		}
	}
	trans, err := newTransport()
	if err != nil {
		return err
	}
	// the log is replayed into an empty table.  the table of this node
	// already has the commands, and a second run of them changes it.
	scratch := &Coordinator{
		cfg:     Config{Protocols: c.cfg.Protocols},
		table:   &cluster.Table{},
		changed: make(chan struct{}),
		failed:  make(chan struct{}),
	}
	membership := raft.Configuration{
		Servers: []raft.Server{{
			Suffrage: raft.Voter,
			ID:       raft.ServerID(c.cfg.ID),
			Address:  raft.ServerAddress(c.raftAddr),
		}},
	}
	recoverErr := raft.RecoverCluster(c.conf, (*fsm)(scratch), c.logs, c.stable, c.snaps, trans, membership)
	r, err := raft.NewRaft(c.conf, (*fsm)(c), c.logs, c.stable, c.snaps, trans)
	if err != nil {
		if t, ok := trans.(raft.WithClose); ok {
			_ = t.Close()
		}
		return errors.Join(recoverErr, err)
	}
	c.current.Store(r)
	if c.Err() != nil {
		_ = r.Shutdown().Error()
	}
	return recoverErr
}
