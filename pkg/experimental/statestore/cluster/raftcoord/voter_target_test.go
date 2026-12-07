package raftcoord

import (
	"context"
	"errors"
	"flag"
	"fmt"
	"math/rand/v2"
	"sort"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/hashicorp/raft"
	"github.com/inngest/inngest/pkg/experimental/statestore/cluster"
	"github.com/inngest/inngest/pkg/experimental/statestore/sim"
	"github.com/stretchr/testify/require"
)

var (
	flagRaftRounds    = flag.Int("statestore.raft.rounds", 5, "pod fault rounds in TestRaftVoterTargetUnderPodFaults, the first rounds use each fault once")
	flagRaftSeed      = flag.Uint64("statestore.raft.seed", 1, "seed for the raftcoord voter target tests")
	flagRaftTimescale = flag.Float64("statestore.raft.timescale", 1, "multiplies the Raft timeouts of the raftcoord voter and bootstrap tests and every real-time bound derived from them")
)

const (
	// vtTarget is the voter count the cluster bootstraps with and must return to.
	vtTarget = 3

	vtLeaseTTL       = 500 * time.Millisecond
	vtMaxDrift       = 20 * time.Millisecond
	vtDeadAfter      = 400 * time.Millisecond
	vtReplaceAfter   = 1600 * time.Millisecond
	vtCheckInterval  = 10 * time.Millisecond
	vtMonoStep       = vtDeadAfter / 4
	vtRealTickPeriod = 2 * vtCheckInterval

	// vtMaxLeaderChanges is how many leader changes one wait accepts.  each
	// leader change restarts the dead-voter timers, so each one adds
	// vtLeaderTermBudget to the wait.
	vtMaxLeaderChanges = 3
)

type vtFault int

const (
	// vtFaultReuseAddr kills a voter and starts a new identity on its Raft address.
	vtFaultReuseAddr vtFault = iota
	// vtFaultNewAddr kills a voter and starts a new identity on a new Raft address.
	vtFaultNewAddr
	// vtFaultRestartWithData kills a voter and restarts the same identity on its data dir.
	vtFaultRestartWithData
	// vtFaultKillLeader kills the leader and starts a new identity in its place.
	vtFaultKillLeader
	// vtFaultLeaderDiesMidReplace kills a voter, then kills the leader inside ReplaceVoter and restarts it on its data dir.
	vtFaultLeaderDiesMidReplace
	// vtFaultLeaderBounce kills a voter, then moves leadership away and back while the first leader is inside ReplaceVoter.
	vtFaultLeaderBounce
	// vtFaultKillNonvoter kills the spare non-voter and starts a new identity in its place.
	// the leader must remove the dead non-voter from the Raft configuration.
	vtFaultKillNonvoter
	vtFaultCount
)

func (f vtFault) String() string {
	switch f {
	case vtFaultReuseAddr:
		return "reuse_addr"
	case vtFaultNewAddr:
		return "new_addr"
	case vtFaultRestartWithData:
		return "restart_with_data"
	case vtFaultKillLeader:
		return "kill_leader"
	case vtFaultLeaderDiesMidReplace:
		return "leader_dies_mid_replace"
	case vtFaultLeaderBounce:
		return "leader_bounce"
	case vtFaultKillNonvoter:
		return "kill_nonvoter"
	default:
		return fmt.Sprintf("fault(%d)", int(f))
	}
}

// vtScaled multiplies a real-time duration by -statestore.raft.timescale.
func vtScaled(d time.Duration) time.Duration {
	return time.Duration(float64(d) * *flagRaftTimescale)
}

// vtTuneRaft uses one-second timeouts.  with shorter timeouts a BoltDB fsync
// on a loaded host makes the leader step down, and each step down restarts the
// dead-voter timers.
func vtTuneRaft(conf *raft.Config) {
	conf.HeartbeatTimeout = vtScaled(time.Second)
	conf.ElectionTimeout = vtScaled(time.Second)
	conf.LeaderLeaseTimeout = vtScaled(time.Second)
	conf.CommitTimeout = 5 * time.Millisecond
	conf.SnapshotThreshold = 1024
}

// vtElectionBound is the real time the table can refuse writes after one
// voter dies.  a follower waits up to two heartbeat timeouts before it starts
// an election, and the bound allows ten elections of two election timeouts.
func vtElectionBound() time.Duration {
	conf := raft.DefaultConfig()
	vtTuneRaft(conf)
	return 2*conf.HeartbeatTimeout + 20*conf.ElectionTimeout + conf.LeaderLeaseTimeout
}

// vtSettleAfter matches the cooldown that the leader applies after each
// replacement, which initAutoVoterReplace derives from the same config.
func vtSettleAfter() time.Duration {
	return max(min(vtReplaceAfter/4, maxVoterReplaceSettleCooldown), vtCheckInterval)
}

// vtLeaderFloor is the virtual time a new leader waits before it can replace
// or prune a member.  initAutoVoterReplace derives the same value from the
// same config.
func vtLeaderFloor() time.Duration {
	return max(2*vtDeadAfter, maxLastSeenRefresh)
}

// vtLeaderTermBudget is the virtual time one leader change adds to a wait.
// the new leader can replace a voter only after its floor and a full
// VoterReplaceAfter.
func vtLeaderTermBudget() time.Duration {
	return vtLeaderFloor() + vtReplaceAfter + vtSettleAfter()
}

// vtQuietBudget is the virtual time one round can take to return to the
// target with one leader.  it covers a join that waits out a leader grace
// window and a dead lease, then a full replacement.
func vtQuietBudget() time.Duration {
	return vtDeadAfter + vtReplaceAfter + 2*(vtLeaseTTL+vtMaxDrift) + vtSettleAfter() + 4*vtMonoStep
}

type vtPod struct {
	id     string
	addr   string
	raddr  string
	az     string
	dir    string
	bootID string
	boots  int
	voter  bool
	trans  *raft.InmemTransport
	coord  *RaftCoordinator
	alive  bool
	// registered is set once the routing table has a row with bootID.
	// reports from a pod without a row are dropped by the lease book.
	registered bool
	paused     bool
	// logStore, logScanned and logScannedTerm record how far checkConfigLog
	// has read the Raft log of this process.
	logStore       any
	logScanned     uint64
	logScannedTerm uint64
}

// vtHook stops one membership change on the leader until the test releases
// it.  match selects the call by node and argument.
type vtHook struct {
	match   func(nodeID, arg string) bool
	fired   chan string
	release chan struct{}
	once    sync.Once
}

func newVTHook(match func(nodeID, arg string) bool) *vtHook {
	return &vtHook{
		match:   match,
		fired:   make(chan string, 1),
		release: make(chan struct{}),
	}
}

func (h *vtHook) open() {
	h.once.Do(func() { close(h.release) })
}

type vtCluster struct {
	t       *testing.T
	rng     *rand.Rand
	clk     *sim.SimClock
	sp      *StaticNet
	pods    []*vtPod
	nextIdx int
	steps   atomic.Int64
	// stepHook stops ReplaceVoter after a step, and addVoterHook stops
	// addVoterLocked just before the AddVoter call to Raft.
	stepHook     atomic.Pointer[vtHook]
	addVoterHook atomic.Pointer[vtHook]
	// hookTimedOut is set when a hook released itself after its timer.  the
	// leader then went on without the fault the test wanted.
	hookTimedOut atomic.Bool
	// lastAdvance is the real time of the last tick that moved virtual time.
	lastAdvance time.Time
	// leaderSeen maps each Raft term to the virtual time when the test first
	// saw its leader.  the leader won at or before that time.
	leaderSeen map[uint64]time.Duration
}

func newVTCluster(t *testing.T, seed uint64) *vtCluster {
	t.Helper()
	clk := sim.NewSimClock(time.Time{})
	// mono time zero is a sentinel in the lease book, so start one lease later.
	clk.Advance(vtLeaseTTL)
	vc := &vtCluster{
		t:           t,
		rng:         rand.New(rand.NewPCG(seed, seed^0x9e3779b97f4a7c15)),
		clk:         clk,
		sp:          NewStaticNet(clk),
		lastAdvance: time.Now(),
		leaderSeen:  map[uint64]time.Duration{},
	}
	t.Cleanup(func() {
		for _, hp := range []*atomic.Pointer[vtHook]{&vc.stepHook, &vc.addVoterHook} {
			if h := hp.Swap(nil); h != nil {
				h.open()
			}
		}
		for _, p := range vc.pods {
			if p.alive {
				_ = p.coord.Close()
			}
		}
	})

	var voters []*vtPod
	for range vtTarget {
		voters = append(voters, vc.newPod(""))
	}
	spare := vc.newPod("")
	peers := make([]Peer, 0, len(voters))
	for _, p := range voters {
		peers = append(peers, Peer{
			ID:       p.id,
			RaftAddr: p.raddr,
			Addr:     p.addr,
			Voter:    true,
		})
	}
	for _, p := range voters {
		p.voter = true
		vc.start(p, peers)
	}
	vc.start(spare, nil)

	vc.waitLeader()
	initNodes := make([]cluster.NodeRow, 0, len(vc.pods))
	for _, p := range vc.pods {
		initNodes = append(initNodes, cluster.NodeRow{
			ID:     p.id,
			Addr:   p.addr,
			AZ:     p.az,
			BootID: p.bootID,
			Voter:  p.voter,
		})
	}
	vc.retry("CmdInit", 3*vtElectionBound(), func(ctx context.Context, lead *vtPod) error {
		_, err := lead.coord.Propose(ctx, cluster.Command{
			Type:          cluster.CmdInit,
			Nodes:         initNodes,
			RF:            2,
			NumRunShards:  3,
			NumIdemShards: 1,
			LeaseTTLMS:    vtLeaseTTL.Milliseconds(),
		})
		if errors.Is(err, cluster.ErrAlreadyExists) {
			return nil
		}
		return err
	})
	for _, p := range vc.pods {
		p.registered = true
	}
	vc.join(spare)
	vc.waitQuiet("setup")
	vc.settle()
	return vc
}

// noteLeader records the virtual time when the test first sees the leader of
// each term, and returns the term.
func (vc *vtCluster) noteLeader(lead *vtPod) uint64 {
	term := lead.coord.Raft().CurrentTerm()
	if _, ok := vc.leaderSeen[term]; !ok {
		vc.leaderSeen[term] = vc.clk.MonoNow()
	}
	return term
}

// floorLeft returns how much longer the current leader waits before it can
// replace or prune a member.  with no leader it returns the full floor.
func (vc *vtCluster) floorLeft() time.Duration {
	lead := vc.leader()
	if lead == nil {
		return vtLeaderFloor()
	}
	seen := vc.leaderSeen[vc.noteLeader(lead)]
	return max(vtLeaderFloor()-(vc.clk.MonoNow()-seen), 0)
}

// settle ticks until the current leader is past its floor.  a fault before
// that point tests only the floor, because the leader replaces no member.
func (vc *vtCluster) settle() {
	vc.t.Helper()
	w := vc.newWait("leader floor", vc.floorLeft())
	for vc.floorLeft() > 0 {
		if w.over() {
			vc.t.Fatalf("leader did not pass its floor within %s", w)
		}
		vc.tick()
	}
}

func (vc *vtCluster) newPod(raddr string) *vtPod {
	vc.nextIdx++
	id := fmt.Sprintf("pod-%02d", vc.nextIdx)
	if raddr == "" {
		raddr = "raft-" + id
	}
	p := &vtPod{
		id:    id,
		addr:  fmt.Sprintf("10.70.0.%d:7000", vc.nextIdx),
		raddr: raddr,
		az:    fmt.Sprintf("az-%c", 'a'+rune(vc.rng.IntN(3))),
		dir:   vc.t.TempDir(),
	}
	vc.pods = append(vc.pods, p)
	return p
}

// start runs the pod process.  the pod keeps its data dir across restarts and
// takes a new boot ID, the same as a pod restart that keeps its volume.
func (vc *vtCluster) start(p *vtPod, peers []Peer) {
	vc.t.Helper()
	p.boots++
	p.bootID = fmt.Sprintf("boot-%s-%d", p.id, p.boots)
	_, p.trans = NewInmemTransport(p.raddr)
	vc.link(p)
	podID := p.id
	cfg := Config{
		ID:                        p.id,
		Addr:                      p.addr,
		RaftAddr:                  p.raddr,
		Peers:                     peers,
		NoBootstrap:               len(peers) == 0,
		DiscoveryInterval:         vtCheckInterval,
		DataDir:                   p.dir,
		Clock:                     vc.clk,
		LeaseTTL:                  vtLeaseTTL,
		MaxDrift:                  vtMaxDrift,
		RaftTransport:             p.trans,
		TuneRaft:                  vtTuneRaft,
		VoterReplaceAfter:         vtReplaceAfter,
		VoterDeadAfter:            vtDeadAfter,
		VoterReplaceCheckInterval: vtCheckInterval,
		OnVoterReplaceStep: func(stage string, _ int) {
			vc.steps.Add(1)
			vc.stop(&vc.stepHook, podID, stage)
		},
		OnBeforeAddVoter: func(id string, _ uint64) {
			vc.stop(&vc.addVoterHook, podID, id)
		},
	}
	coord, err := vc.sp.Start(cfg)
	require.NoError(vc.t, err)
	p.coord = coord
	p.alive = true
	p.registered = false
	p.paused = false
}

// stop runs on the leader inside a membership change.  when the armed hook
// matches, the leader waits until the test has cut its links or moved
// leadership.  without this wait the change can finish before the fault.
func (vc *vtCluster) stop(hp *atomic.Pointer[vtHook], nodeID, arg string) {
	h := hp.Load()
	if h == nil || !h.match(nodeID, arg) || !hp.CompareAndSwap(h, nil) {
		return
	}
	h.fired <- nodeID
	select {
	case <-h.release:
	case <-time.After(4 * vtElectionBound()):
		vc.hookTimedOut.Store(true)
	}
}

func (vc *vtCluster) requireHookReleasedByTest() {
	vc.t.Helper()
	require.False(vc.t, vc.hookTimedOut.Load(), "a leader stopped in a test hook went on after the hook timer, not after the test released it")
}

// link connects the Raft transport of p with every live pod.
func (vc *vtCluster) link(p *vtPod) {
	for _, o := range vc.pods {
		if o == p || !o.alive {
			continue
		}
		o.trans.Connect(p.trans.LocalAddr(), p.trans)
		p.trans.Connect(o.trans.LocalAddr(), o.trans)
	}
}

// cut removes every Raft link to and from p.  this is how a dead pod looks to
// the others before its process exits.
func (vc *vtCluster) cut(p *vtPod) {
	for _, o := range vc.pods {
		if o == p || !o.alive {
			continue
		}
		o.trans.Disconnect(p.trans.LocalAddr())
		p.trans.Disconnect(o.trans.LocalAddr())
	}
}

func (vc *vtCluster) kill(p *vtPod) {
	vc.t.Helper()
	require.True(vc.t, p.alive, "kill of dead pod %s", p.id)
	vc.cut(p)
	// read the log of p before its process exits, so no entry of p is lost to
	// the check.
	vc.checkConfigLog()
	require.NoError(vc.t, p.coord.Close())
	p.alive = false
}

func (vc *vtCluster) pod(id string) *vtPod {
	for _, p := range vc.pods {
		if p.id == id {
			return p
		}
	}
	return nil
}

func (vc *vtCluster) leader() *vtPod {
	for _, p := range vc.pods {
		if p.alive && p.coord.IsLeader() {
			return p
		}
	}
	return nil
}

func (vc *vtCluster) waitLeader() *vtPod {
	vc.t.Helper()
	deadline := time.Now().Add(vtElectionBound())
	for time.Now().Before(deadline) {
		if l := vc.leader(); l != nil {
			return l
		}
		time.Sleep(vtRealTickPeriod)
	}
	vc.t.Fatalf("no leader within %s", vtElectionBound())
	return nil
}

// retry runs fn on the leader until it succeeds or bound passes.
func (vc *vtCluster) retry(what string, bound time.Duration, fn func(ctx context.Context, lead *vtPod) error) {
	vc.t.Helper()
	deadline := time.Now().Add(bound)
	err := errors.New("no leader")
	for time.Now().Before(deadline) {
		if lead := vc.leader(); lead != nil {
			ctx, cancel := context.WithTimeout(context.Background(), vtElectionBound())
			err = fn(ctx, lead)
			cancel()
			if err == nil {
				return
			}
		}
		time.Sleep(vtRealTickPeriod)
	}
	vc.t.Fatalf("%s did not succeed within %s: %v", what, bound, err)
}

func (vc *vtCluster) voters() (map[string]bool, *vtPod) {
	lead := vc.leader()
	if lead == nil {
		return nil, nil
	}
	cfg, err := lead.coord.Configuration()
	if err != nil {
		return nil, nil
	}
	out := map[string]bool{}
	for _, s := range cfg.Servers {
		out[nodeIDOf(s.ID)] = s.Suffrage == raft.Voter
	}
	return out, lead
}

func voterIDs(members map[string]bool) []string {
	var ids []string
	for id, v := range members {
		if v {
			ids = append(ids, id)
		}
	}
	sort.Strings(ids)
	return ids
}

// tick sends one heartbeat for each live, registered and unpaused pod to the
// leader, and moves virtual time one step only when every heartbeat was
// accepted.  virtual time stands still while there is no leader, so an
// election does not use up a dead-voter timer.  the test fails when virtual
// time does not move for one election bound.
func (vc *vtCluster) tick() bool {
	vc.t.Helper()
	if stalled := time.Since(vc.lastAdvance); stalled > vtElectionBound() {
		vc.t.Fatalf("virtual time did not move for %s, no leader accepted every heartbeat", stalled.Round(time.Millisecond))
	}
	lead := vc.leader()
	if lead == nil {
		time.Sleep(vtRealTickPeriod)
		return false
	}
	vc.noteLeader(lead)
	ctx, cancel := context.WithTimeout(context.Background(), vtElectionBound())
	defer cancel()
	var (
		wg     sync.WaitGroup
		failed atomic.Int64
	)
	now := vc.clk.MonoNow()
	for _, p := range vc.pods {
		if !p.alive || !p.registered || p.paused {
			continue
		}
		rep := cluster.NodeReport{
			NodeID:   p.id,
			BootID:   p.bootID,
			SentMono: now,
		}
		wg.Go(func() {
			if _, err := lead.coord.Report(ctx, rep); err != nil {
				failed.Add(1)
			}
		})
	}
	wg.Wait()
	if failed.Load() > 0 {
		time.Sleep(vtRealTickPeriod)
		return false
	}
	vc.clk.Advance(vtMonoStep)
	vc.lastAdvance = time.Now()
	time.Sleep(vtRealTickPeriod)
	vc.checkConfigLog()
	return true
}

// vtWait bounds one wait in virtual time.  each leader change seen during the
// wait adds vtLeaderTermBudget, up to vtMaxLeaderChanges.
type vtWait struct {
	vc      *vtCluster
	what    string
	start   time.Duration
	budget  time.Duration
	term    uint64
	leader  string
	changes int
}

func (vc *vtCluster) newWait(what string, budget time.Duration) *vtWait {
	w := &vtWait{
		vc:     vc,
		what:   what,
		start:  vc.clk.MonoNow(),
		budget: budget,
	}
	w.observe()
	return w
}

func (w *vtWait) observe() {
	lead := w.vc.leader()
	if lead == nil {
		return
	}
	term := w.vc.noteLeader(lead)
	if w.leader != "" && (lead.id != w.leader || term != w.term) {
		w.changes++
		if w.changes > vtMaxLeaderChanges {
			w.vc.t.Fatalf("%s: %d leader changes, more than the %d a wait accepts", w.what, w.changes, vtMaxLeaderChanges)
		}
		w.budget += vtLeaderTermBudget()
	}
	w.leader = lead.id
	w.term = term
}

// over reports whether the wait used up its virtual budget.
func (w *vtWait) over() bool {
	w.observe()
	return w.vc.clk.MonoNow()-w.start > w.budget
}

func (w *vtWait) String() string {
	return fmt.Sprintf("%s virtual time and %d leader changes", w.budget, w.changes)
}

// runFor ticks until budget of virtual time has passed.  each tick calls
// check when it is not nil.
func (vc *vtCluster) runFor(budget time.Duration, check func()) {
	vc.t.Helper()
	start := vc.clk.MonoNow()
	for vc.clk.MonoNow()-start < budget {
		vc.tick()
		if check != nil {
			check()
		}
	}
}

// quiet reports whether the leader has exactly vtTarget voters, every server
// in the Raft configuration is a live pod on its own address, and every live
// pod is in the configuration.
func (vc *vtCluster) quiet() (bool, string) {
	members, lead := vc.voters()
	if lead == nil {
		return false, "no leader"
	}
	if n := len(voterIDs(members)); n != vtTarget {
		return false, fmt.Sprintf("leader %s has %d voters %v", lead.id, n, members)
	}
	for id := range members {
		p := vc.pod(id)
		if p == nil || !p.alive {
			return false, fmt.Sprintf("config member %s is not a live pod, config %v", id, members)
		}
	}
	for _, p := range vc.pods {
		if _, ok := members[p.id]; p.alive && !ok {
			return false, fmt.Sprintf("live pod %s is not in config %v", p.id, members)
		}
	}
	return true, ""
}

func (vc *vtCluster) waitQuiet(what string) {
	vc.t.Helper()
	w := vc.newWait(what, vtQuietBudget()+vc.floorLeft())
	stable := 0
	for {
		ok, why := vc.quiet()
		if ok {
			stable++
			if stable >= 3 {
				vc.requireHookReleasedByTest()
				return
			}
		} else {
			stable = 0
		}
		if w.over() {
			vc.t.Fatalf("%s: cluster did not return to %d live voters within %s: %s", what, vtTarget, w, why)
		}
		vc.tick()
	}
}

// waitFor ticks until cond is true or the virtual budget of a quiet wait is used.
func (vc *vtCluster) waitFor(what string, cond func() bool) {
	vc.t.Helper()
	w := vc.newWait(what, vtQuietBudget()+vc.floorLeft())
	for !cond() {
		if w.over() {
			vc.t.Fatalf("%s did not happen within %s", what, w)
		}
		vc.tick()
	}
}

// checkConfigLog reads the configuration entries that are in the Raft log of
// each live pod when it runs.  each entry must have vtTarget-1 to vtTarget
// voters.  an entry that one leader appended and a later leader overwrote
// before this scan is not seen.
func (vc *vtCluster) checkConfigLog() {
	vc.t.Helper()
	for _, p := range vc.pods {
		if !p.alive || p.coord.boltStore == nil {
			continue
		}
		store := p.coord.boltStore
		if p.logStore != any(store) {
			p.logStore = store
			p.logScanned = 0
			p.logScannedTerm = 0
		}
		first, err := store.FirstIndex()
		if err != nil {
			continue
		}
		last, err := store.LastIndex()
		if err != nil {
			continue
		}
		if p.logScanned > 0 {
			// a new leader can overwrite the end of the log.  a changed term
			// at the last scanned index means the scan starts again.
			var entry raft.Log
			if err := store.GetLog(p.logScanned, &entry); err != nil || entry.Term != p.logScannedTerm {
				p.logScanned = 0
				p.logScannedTerm = 0
			}
		}
		for idx := max(p.logScanned+1, first); idx <= last; idx++ {
			var entry raft.Log
			if err := store.GetLog(idx, &entry); err != nil {
				continue
			}
			p.logScanned = idx
			p.logScannedTerm = entry.Term
			if entry.Type != raft.LogConfiguration {
				continue
			}
			cfg := raft.DecodeConfiguration(entry.Data)
			voters := 0
			for _, srv := range cfg.Servers {
				if srv.Suffrage == raft.Voter {
					voters++
				}
			}
			if voters < vtTarget-1 || voters > vtTarget {
				vc.t.Fatalf("pod %s log index %d term %d has %d voters, want %d to %d: %+v",
					p.id, idx, entry.Term, voters, vtTarget-1, vtTarget, cfg.Servers)
			}
		}
	}
}

// join sends the pod's join request to the leader, which is what the
// discovery loop of a new pod does.  the leader refuses a reused Raft address
// until its grace window and the dead pod's lease have passed.
func (vc *vtCluster) join(p *vtPod) {
	vc.t.Helper()
	w := vc.newWait("join "+p.id, 2*(vtLeaseTTL+vtMaxDrift)+4*vtMonoStep)
	var last JoinReply
	for !w.over() {
		if lead := vc.leader(); lead != nil {
			ctx, cancel := context.WithTimeout(context.Background(), vtElectionBound())
			last = lead.coord.HandleJoin(ctx, JoinRequest{
				ID:       p.id,
				RaftID:   p.coord.RaftID(),
				RaftAddr: p.raddr,
				Addr:     p.addr,
			})
			cancel()
			if last.OK {
				return
			}
		}
		vc.tick()
	}
	vc.t.Fatalf("join of %s at %s not accepted within %s: %+v", p.id, p.raddr, w, last)
}

// register writes the pod's current boot into the routing table, which is
// what a storage node does on each start.
func (vc *vtCluster) register(p *vtPod) {
	vc.t.Helper()
	vc.retry("register "+p.id, 3*vtElectionBound(), func(ctx context.Context, lead *vtPod) error {
		_, err := lead.coord.Propose(ctx, cluster.Command{
			Type: cluster.CmdRegisterNode,
			Node: cluster.NodeRow{
				ID:     p.id,
				Addr:   p.addr,
				AZ:     p.az,
				BootID: p.bootID,
			},
		})
		return err
	})
	p.registered = true
	vc.lastAdvance = time.Now()
}

// killAndProbe kills a voter and requires the table to accept a write within
// the election bound.  the cluster was at its target with every member live,
// so it must survive the loss of any one voter.
func (vc *vtCluster) killAndProbe(victim *vtPod) {
	vc.t.Helper()
	before := vc.clk.MonoNow()
	vc.kill(victim)
	start := time.Now()
	vc.retry("write after loss of "+victim.id, vtElectionBound(), func(ctx context.Context, lead *vtPod) error {
		self := vc.pod(lead.id)
		_, err := lead.coord.Propose(ctx, cluster.Command{
			Type: cluster.CmdRegisterNode,
			Node: cluster.NodeRow{
				ID:     self.id,
				Addr:   self.addr,
				AZ:     self.az,
				BootID: self.bootID,
			},
		})
		return err
	})
	require.Equal(vc.t, before, vc.clk.MonoNow())
	vc.lastAdvance = time.Now()
	vc.t.Logf("table accepted a write %s after loss of voter %s", time.Since(start).Round(time.Millisecond), victim.id)
}

func (vc *vtCluster) pickVoter(includeLeader bool) *vtPod {
	vc.t.Helper()
	members, lead := vc.voters()
	require.NotNil(vc.t, lead)
	var ids []string
	for _, id := range voterIDs(members) {
		if id != lead.id || includeLeader {
			ids = append(ids, id)
		}
	}
	require.NotEmpty(vc.t, ids)
	return vc.pod(ids[vc.rng.IntN(len(ids))])
}

func (vc *vtCluster) spare() *vtPod {
	vc.t.Helper()
	members, lead := vc.voters()
	require.NotNil(vc.t, lead)
	for _, p := range vc.pods {
		if isVoter, ok := members[p.id]; ok && !isVoter && p.alive {
			return p
		}
	}
	vc.t.Fatalf("no spare non-voter in %v", members)
	return nil
}

// replacePod starts a new identity for victim and joins it.  with sameAddr
// the new identity takes the victim's Raft address, the same as a pod that
// restarts with the same IP and no volume.
func (vc *vtCluster) replacePod(victim *vtPod, sameAddr bool) *vtPod {
	vc.t.Helper()
	raddr := ""
	if sameAddr {
		raddr = victim.raddr
	}
	p := vc.newPod(raddr)
	vc.start(p, nil)
	vc.register(p)
	vc.join(p)
	return p
}

// waitHook ticks until the hook fires and returns the node that stopped in it.
func (vc *vtCluster) waitHook(what string, h *vtHook) *vtPod {
	vc.t.Helper()
	w := vc.newWait(what, vtQuietBudget()+vc.floorLeft())
	for {
		select {
		case id := <-h.fired:
			return vc.pod(id)
		default:
		}
		if w.over() {
			vc.t.Fatalf("%s did not happen within %s", what, w)
		}
		vc.tick()
	}
}

func (vc *vtCluster) runRound(round int, fault vtFault) {
	vc.t.Helper()
	switch fault {
	case vtFaultReuseAddr, vtFaultNewAddr:
		victim := vc.pickVoter(false)
		vc.t.Logf("round %d %s: victim %s", round, fault, victim.id)
		vc.killAndProbe(victim)
		// the new pod starts at a random time inside the dead-voter window.
		vc.runFor(time.Duration(vc.rng.IntN(int((vtDeadAfter+vtReplaceAfter)/vtMonoStep)))*vtMonoStep, nil)
		vc.replacePod(victim, fault == vtFaultReuseAddr)

	case vtFaultKillLeader:
		victim := vc.leader()
		require.NotNil(vc.t, victim)
		vc.t.Logf("round %d %s: victim %s", round, fault, victim.id)
		vc.killAndProbe(victim)
		vc.replacePod(victim, vc.rng.IntN(2) == 0)

	case vtFaultRestartWithData:
		// a leader inside its floor replaces no voter, so the check below
		// needs a leader past its floor.
		vc.settle()
		victim := vc.pickVoter(true)
		before, _ := vc.voters()
		vc.t.Logf("round %d %s: victim %s", round, fault, victim.id)
		vc.killAndProbe(victim)
		// the victim is silent for less than VoterReplaceAfter, so the leader
		// must not replace it.  three steps cover the last report before the
		// kill, the restart, and the first report after it.
		maxDown := int(vtReplaceAfter/vtMonoStep) - 3
		down := time.Duration(1+vc.rng.IntN(maxDown)) * vtMonoStep
		same := func() {
			members, lead := vc.voters()
			if lead == nil {
				return
			}
			require.Equal(vc.t, voterIDs(before), voterIDs(members),
				"voter %s was replaced although it was down for less than %s", victim.id, vtReplaceAfter)
		}
		vc.runFor(down, same)
		vc.start(victim, nil)
		vc.register(victim)
		vc.runFor(vtDeadAfter+vtReplaceAfter+vtSettleAfter(), same)

	case vtFaultLeaderDiesMidReplace:
		victim := vc.pickVoter(false)
		stage := []string{"nonvoter_caught_up", "old_removed"}[vc.rng.IntN(2)]
		h := newVTHook(func(_, arg string) bool { return arg == stage })
		vc.stepHook.Store(h)
		vc.t.Logf("round %d %s: victim %s, leader dies at %s", round, fault, victim.id, stage)
		vc.killAndProbe(victim)
		vc.replacePod(victim, false)

		lead := vc.waitHook("replace step "+stage, h)
		vc.cut(lead)
		vc.checkConfigLog()
		h.open()
		require.NoError(vc.t, lead.coord.Close())
		lead.alive = false
		vc.t.Logf("leader %s died at %s", lead.id, stage)
		// one voter is dead and the leader is down, so there is no quorum
		// until the leader restarts on its data dir.
		for range 1 + vc.rng.IntN(4) {
			vc.tick()
		}
		vc.start(lead, nil)
		vc.register(lead)

	case vtFaultLeaderBounce:
		vc.runLeaderBounce(round, vc.rng.IntN(2) == 0)

	case vtFaultKillNonvoter:
		victim := vc.spare()
		vc.t.Logf("round %d %s: victim %s", round, fault, victim.id)
		vc.kill(victim)
		vc.replacePod(victim, vc.rng.IntN(2) == 0)

	default:
		vc.t.Fatalf("unknown fault %d", fault)
	}
	vc.waitQuiet(fmt.Sprintf("round %d %s", round, fault))
	members, lead := vc.voters()
	vc.t.Logf("round %d %s: quiet, leader %s, voters %v", round, fault, lead.id, voterIDs(members))
}

// transfer moves leadership from one pod to another and waits until the
// target is the leader.  it retries because a transfer fails when the target
// is not caught up.
func (vc *vtCluster) transfer(from, to *vtPod) {
	vc.t.Helper()
	deadline := time.Now().Add(3 * vtElectionBound())
	for time.Now().Before(deadline) {
		if to.coord.IsLeader() {
			vc.lastAdvance = time.Now()
			return
		}
		if from.coord.IsLeader() {
			_ = from.coord.Raft().LeadershipTransferToServer(raft.ServerID(to.coord.RaftID()), raft.ServerAddress(to.raddr)).Error()
		}
		time.Sleep(vtRealTickPeriod)
	}
	vc.t.Fatalf("leadership did not move from %s to %s within %s", from.id, to.id, 3*vtElectionBound())
}

// runLeaderBounce forces a leader to apply a membership change that it
// decided in an older term.  the first leader picks the new pod and stops
// inside ReplaceVoter.  the second leader then promotes the spare pod, and
// leadership moves back before the first leader goes on.  with atAddVoter the
// first leader stops just before the AddVoter call to Raft, after its term
// checks, so only the configuration index check can refuse the promotion.
// without it the first leader stops after it removes the dead voter, before
// its term checks.  a promotion that goes through adds a fourth voter.
func (vc *vtCluster) runLeaderBounce(round int, atAddVoter bool) {
	vc.t.Helper()
	spare := vc.spare()
	victim := vc.pickVoter(false)
	var fresh atomic.Pointer[vtPod]
	var h *vtHook
	if atAddVoter {
		h = newVTHook(func(_, id string) bool {
			p := fresh.Load()
			return p != nil && nodeIDOf(raft.ServerID(id)) == p.id
		})
		vc.addVoterHook.Store(h)
	} else {
		h = newVTHook(func(_, stage string) bool { return stage == "old_removed" })
		vc.stepHook.Store(h)
	}
	vc.t.Logf("round %d %s: victim %s, spare %s, stop at AddVoter %v", round, vtFaultLeaderBounce, victim.id, spare.id, atAddVoter)

	// the spare sends no heartbeat, so the first leader can pick only the new pod.
	spare.paused = true
	vc.killAndProbe(victim)
	fresh.Store(vc.replacePod(victim, false))

	first := vc.waitHook("first leader stops inside ReplaceVoter", h)
	members, _ := vc.voters()
	var second *vtPod
	for _, id := range voterIDs(members) {
		if id != first.id {
			second = vc.pod(id)
		}
	}
	require.NotNil(vc.t, second, "no second voter in %v", members)

	// the new pod goes silent and the spare comes back, so the second leader
	// promotes the spare.
	fresh.Load().paused = true
	spare.paused = false
	vc.transfer(first, second)
	vc.waitFor(fmt.Sprintf("second leader %s restores %d voters", second.id, vtTarget), func() bool {
		members, lead := vc.voters()
		return lead == second && len(voterIDs(members)) == vtTarget
	})
	vc.transfer(second, first)
	vc.t.Logf("leadership moved %s to %s and back, releasing %s", first.id, second.id, first.id)
	h.open()
	fresh.Load().paused = false
}

// TestRaftVoterTargetUnderPodFaults runs seeded rounds of pod faults on real
// raftcoord nodes.  after each round the leader must have exactly three
// voters that are all live pods, and the table must accept a write after the
// loss of one more voter.  a cluster that stays at two voters fails the
// write after the next loss.
func TestRaftVoterTargetUnderPodFaults(t *testing.T) {
	if testing.Short() {
		t.Skip("takes more than 60s, the dedicated Raft CI command runs it with -p 1")
	}
	seed := *flagRaftSeed
	rounds := *flagRaftRounds
	vc := newVTCluster(t, seed)
	t.Logf("seed %d rounds %d", seed, rounds)

	// the first rounds use each voter fault once.  leader_bounce and
	// kill_nonvoter come next and run only with more rounds, which keeps the
	// default run short.  TestRaftVoterReplaceAcrossLeaderBounce also runs the bounce.
	faults := []vtFault{
		vtFaultReuseAddr,
		vtFaultNewAddr,
		vtFaultRestartWithData,
		vtFaultKillLeader,
		vtFaultLeaderDiesMidReplace,
	}
	vc.rng.Shuffle(len(faults), func(i, j int) {
		faults[i], faults[j] = faults[j], faults[i]
	})
	faults = append(faults, vtFaultLeaderBounce, vtFaultKillNonvoter)
	choices := len(faults)
	for len(faults) < rounds {
		faults = append(faults, faults[vc.rng.IntN(choices)])
	}
	for i, f := range faults[:rounds] {
		vc.runRound(i, f)
	}

	victim := vc.pickVoter(true)
	vc.killAndProbe(victim)
}

// TestRaftVoterSlowHeartbeatNotReplaced makes a voter miss heartbeats and
// Raft contact for less than the dead-voter threshold many times in a row.
// the leader must never replace it, even though the total silence is far
// longer than the threshold.  a pause longer than the threshold must then
// replace it, which shows the spare non-voter was a valid candidate the whole
// time.  a voter that misses only heartbeats and still replies to Raft
// traffic must never be marked dead.
func TestRaftVoterSlowHeartbeatNotReplaced(t *testing.T) {
	vc := newVTCluster(t, *flagRaftSeed)
	victim := vc.pickVoter(false)
	before, lead := vc.voters()
	require.NotNil(t, lead)
	steps := vc.steps.Load()

	same := func() {
		members, lead := vc.voters()
		if lead == nil {
			return
		}
		require.Equal(t, voterIDs(before), voterIDs(members),
			"slow voter %s was replaced after a pause shorter than %s", victim.id, vtReplaceAfter)
		require.Equal(t, steps, vc.steps.Load(), "the leader started ReplaceVoter for a slow voter")
	}
	tracked := func() bool {
		lead := vc.leader()
		if lead == nil {
			return false
		}
		_, ok := lead.coord.AutoVoterReplaceDebug().TrackedDeadVoters[victim.coord.RaftID()]
		return ok
	}
	pause := func(on bool) {
		victim.paused = on
		if on {
			vc.cut(victim)
		} else {
			vc.link(victim)
		}
	}

	// a voter that sends no heartbeat but replies to Raft traffic is live.
	victim.paused = true
	vc.runFor(vtDeadAfter+vtReplaceAfter+vtSettleAfter()+4*vtMonoStep, func() {
		same()
		require.False(t, tracked(), "voter %s marked dead although it replies to Raft traffic", victim.id)
	})
	victim.paused = false
	vc.runFor(vtMonoStep, same)

	// a pause of three steps stays inside VoterDeadAfter, so the leader must
	// not mark the voter dead.
	for range 3 {
		pause(true)
		vc.runFor(vtDeadAfter-vtMonoStep, func() {
			same()
			require.False(t, tracked(), "voter %s marked dead after a pause shorter than %s", victim.id, vtDeadAfter)
		})
		pause(false)
		vc.runFor(vtMonoStep, same)
	}

	// a pause two steps shorter than VoterReplaceAfter marks the voter dead
	// but must not replace it.  the leader can count the pause from the
	// LastSeenMS of the voter in the routing table, which is at most
	// VoterReplaceAfter/2 old when the pause starts, so the safe pause is
	// shorter than VoterReplaceAfter and not VoterDeadAfter plus VoterReplaceAfter.
	for cycle := range 3 {
		sawTracked := false
		pause(true)
		vc.runFor(vtReplaceAfter-2*vtMonoStep, func() {
			same()
			sawTracked = sawTracked || tracked()
		})
		pause(false)
		vc.runFor(vtMonoStep, same)
		require.True(t, sawTracked, "cycle %d: leader never marked the silent voter %s dead", cycle, victim.id)
	}
	vc.runFor(vtDeadAfter+vtReplaceAfter, same)

	// a pause longer than the threshold must replace the voter.
	pause(true)
	vc.waitFor("replacement of silent voter "+victim.id, func() bool {
		members, lead := vc.voters()
		return lead != nil && !members[victim.id] && len(voterIDs(members)) == vtTarget
	})
	require.Greater(t, vc.steps.Load(), steps)
}

// TestRaftVoterReplaceAcrossLeaderBounce forces one leader to finish a voter
// replacement after leadership moved to another voter and back.  the other
// leader changes the membership in between.  the configuration log must never
// show more than three or fewer than two voters, and the cluster must return
// to three live voters.  the stop after the dead voter is removed tests the
// term check.  the stop just before the AddVoter call tests the configuration
// index check.
func TestRaftVoterReplaceAcrossLeaderBounce(t *testing.T) {
	for _, atAddVoter := range []bool{false, true} {
		t.Run(fmt.Sprintf("stop_at_add_voter=%v", atAddVoter), func(t *testing.T) {
			vc := newVTCluster(t, *flagRaftSeed)
			vc.runLeaderBounce(0, atAddVoter)
			vc.waitQuiet("after leader bounce")
			vc.checkConfigLog()
		})
	}
}

// TestRaftVoterCandidateMustBeLiveAndCaughtUp kills a voter while the only
// non-voter cannot take its place.  first the non-voter sends no heartbeat,
// and the leader must not promote it.  then it sends heartbeats but its Raft
// links are cut, so it cannot catch up, and the leader must not promote it.
// when its links come back, the leader must replace the dead voter with it.
func TestRaftVoterCandidateMustBeLiveAndCaughtUp(t *testing.T) {
	vc := newVTCluster(t, *flagRaftSeed)
	spare := vc.spare()
	victim := vc.pickVoter(false)
	notPromoted := func(why string) func() {
		return func() {
			members, lead := vc.voters()
			if lead == nil {
				return
			}
			require.False(t, members[spare.id], "non-voter %s was promoted although %s", spare.id, why)
		}
	}

	spare.paused = true
	vc.killAndProbe(victim)
	vc.runFor(vtDeadAfter+vtReplaceAfter+vtSettleAfter()+4*vtMonoStep, notPromoted("it sends no heartbeat"))

	vc.cut(spare)
	spare.paused = false
	vc.runFor(vtDeadAfter+vtReplaceAfter+vtSettleAfter()+4*vtMonoStep, notPromoted("its Raft links are cut"))

	vc.link(spare)
	vc.waitQuiet("replacement once the non-voter catches up")
	members, _ := vc.voters()
	require.True(t, members[spare.id], "non-voter %s was not promoted after it caught up: %v", spare.id, members)
}
