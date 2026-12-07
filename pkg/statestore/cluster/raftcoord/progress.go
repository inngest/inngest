package raftcoord

import (
	"errors"
	"io"
	"sync"
	"sync/atomic"
	"time"

	"github.com/hashicorp/raft"
)

// progressTracker records the highest Raft log/snapshot index acknowledged by
// each peer through outbound replication RPCs on the leader.
type progressTracker struct {
	mu      sync.Mutex
	matched map[raft.ServerID]uint64
	changed chan struct{}
	// contact is the monotonic time of the last reply from each peer to an
	// AppendEntries or InstallSnapshot call of this leader.  New sets nowMono.
	// while nowMono is nil, no contact is recorded.
	contact map[raft.ServerID]time.Duration
	nowMono func() time.Duration
}

func newProgressTracker() *progressTracker {
	return &progressTracker{
		matched: make(map[raft.ServerID]uint64),
		changed: make(chan struct{}),
		contact: make(map[raft.ServerID]time.Duration),
	}
}

func (t *progressTracker) recordContact(id raft.ServerID) {
	if t.nowMono == nil {
		return
	}
	now := t.nowMono()
	t.mu.Lock()
	t.contact[id] = now
	t.mu.Unlock()
}

// inContact reports whether the peer replied to this leader in the last
// within of monotonic time.  the voter replacement loop does not replace a
// voter that is in contact, even when its heartbeat reports stop.
func (t *progressTracker) inContact(id raft.ServerID, nowMono, within time.Duration) bool {
	if t == nil {
		return false
	}
	t.mu.Lock()
	at, ok := t.contact[id]
	t.mu.Unlock()
	if !ok {
		return false
	}
	return nowMono < at || nowMono-at <= within
}

func (t *progressTracker) resetPeer(id raft.ServerID) {
	t.mu.Lock()
	delete(t.matched, id)
	t.mu.Unlock()
}

func (t *progressTracker) clearMatched() {
	t.mu.Lock()
	clear(t.matched)
	clear(t.contact)
	t.broadcastLocked()
	t.mu.Unlock()
}

func (t *progressTracker) matchedIndex(id raft.ServerID) uint64 {
	if t == nil {
		return 0
	}
	t.mu.Lock()
	m := t.matched[id]
	t.mu.Unlock()
	return m
}

func (t *progressTracker) prunePeers(keep map[raft.ServerID]struct{}) {
	t.mu.Lock()
	for id := range t.matched {
		if _, ok := keep[id]; !ok {
			delete(t.matched, id)
		}
	}
	for id := range t.contact {
		if _, ok := keep[id]; !ok {
			delete(t.contact, id)
		}
	}
	t.mu.Unlock()
}

func (t *progressTracker) recordIndex(id raft.ServerID, idx uint64) {
	if idx == 0 {
		return
	}
	t.mu.Lock()
	if idx > t.matched[id] {
		t.matched[id] = idx
		t.broadcastLocked()
	}
	t.mu.Unlock()
}

func (t *progressTracker) recordAppend(id raft.ServerID, args *raft.AppendEntriesRequest) {
	if args == nil {
		return
	}
	var idx uint64
	if n := len(args.Entries); n > 0 {
		idx = args.Entries[n-1].Index
	} else {
		idx = args.PrevLogEntry
	}
	t.recordIndex(id, idx)
}

func (t *progressTracker) broadcastLocked() {
	close(t.changed)
	t.changed = make(chan struct{})
}

func (t *progressTracker) matchAndWaitCh(id raft.ServerID) (uint64, <-chan struct{}) {
	t.mu.Lock()
	m := t.matched[id]
	ch := t.changed
	t.mu.Unlock()
	return m, ch
}

var (
	errRPCNotJoined  = errors.New("raftcoord: refused, this process has not joined a Raft cluster")
	errVoteNotVoter  = errors.New("raftcoord: vote refused, this server is not a voter in its own configuration")
	errVoteNotMember = errors.New("raftcoord: vote refused, this server is not a member of its own configuration")
	errVoteLogBehind = errors.New("raftcoord: vote refused, the log of the candidate is behind the log of this server")
)

// rpcGate refuses inbound Raft RPCs that this process must not answer.
// hashicorp/raft does not check the target server ID, so a process on the
// Raft address of a dead server gets the RPCs sent to that server.  without
// the gate, a candidate without a committed entry can win with its vote.
type rpcGate struct {
	// joined is true once this process has a Raft store with state, has
	// bootstrapped, or a leader has accepted its join request.
	joined atomic.Bool
	// isVoter reports whether this server is a voter in its own latest
	// configuration.  it is nil until the Raft instance exists.
	isVoter atomic.Pointer[func() bool]
	// mayVote reports whether this server is a voter or a nonvoter in its own
	// latest configuration and no other server of that configuration has its
	// Raft address.  it is nil until the Raft instance exists.
	mayVote atomic.Pointer[func() bool]
	// lastEntry returns the index and term of the last entry of the Raft
	// log of this server, or of its last snapshot when that is newer.  it is
	// nil until the Raft instance exists.
	lastEntry atomic.Pointer[func() (index, term uint64)]

	once sync.Once
	out  chan raft.RPC
	stop chan struct{}
}

// refusal returns the error for an RPC that this process must refuse, or nil.
// AppendEntries and InstallSnapshot need only the join.  RequestVote and
// RequestPreVote also need this server in its own configuration, as a voter
// or a nonvoter.  a nonvoter that refuses votes stops every election when the
// leader dies after it committed the promotion of that nonvoter.  RequestVote
// also needs a candidate log that is not behind the log of this server, and a
// refused request leaves the term of this server unchanged.  without it, a
// removed server that did not learn of its removal raises the term of each
// voter that has the removal entry.  TimeoutNow needs this server to be a
// voter, so leadership never moves to a nonvoter.
func (g *rpcGate) refusal(cmd any) error {
	switch cmd.(type) {
	case *raft.RequestVoteRequest, *raft.RequestPreVoteRequest:
		if !g.joined.Load() {
			return errRPCNotJoined
		}
		fn := g.mayVote.Load()
		if fn == nil || !(*fn)() {
			return errVoteNotMember
		}
		if req, ok := cmd.(*raft.RequestVoteRequest); ok {
			last := g.lastEntry.Load()
			if last == nil {
				return errVoteLogBehind
			}
			index, term := (*last)()
			if req.LastLogTerm < term || (req.LastLogTerm == term && req.LastLogIndex < index) {
				return errVoteLogBehind
			}
		}
	case *raft.TimeoutNowRequest:
		if !g.joined.Load() {
			return errRPCNotJoined
		}
		fn := g.isVoter.Load()
		if fn == nil || !(*fn)() {
			return errVoteNotVoter
		}
	case *raft.AppendEntriesRequest, *raft.InstallSnapshotRequest:
		if !g.joined.Load() {
			return errRPCNotJoined
		}
	}
	return nil
}

// refuse answers rpc with err and an empty response of the right type, and
// reads the snapshot data of an InstallSnapshot first.  the term of neither
// side changes, and the sender retries later.  the in-memory pipeline of
// hashicorp/raft reads the response also when the call fails.
func refuse(rpc raft.RPC, err error) {
	if rpc.Reader != nil {
		_, _ = io.Copy(io.Discard, rpc.Reader)
	}
	var resp any
	switch rpc.Command.(type) {
	case *raft.AppendEntriesRequest:
		resp = &raft.AppendEntriesResponse{}
	case *raft.InstallSnapshotRequest:
		resp = &raft.InstallSnapshotResponse{}
	case *raft.RequestVoteRequest:
		resp = &raft.RequestVoteResponse{}
	case *raft.RequestPreVoteRequest:
		resp = &raft.RequestPreVoteResponse{}
	case *raft.TimeoutNowRequest:
		resp = &raft.TimeoutNowResponse{}
	}
	rpc.Respond(resp, err)
}

// anonymousVote returns a copy of a RequestVote without the candidate ID.
// requestVote of hashicorp/raft refuses a candidate that is a nonvoter in the
// configuration of this server, and it skips that check when the ID is
// empty.  without the copy, a promoted server that has the committed
// promotion entry gets no vote from a voter that lacks it, and no leader is
// elected.  the copy leaves the request of the candidate unchanged, because
// the in-memory transport sends the same request to every voter.
func anonymousVote(cmd any) any {
	req, ok := cmd.(*raft.RequestVoteRequest)
	if !ok {
		return cmd
	}
	anon := *req
	anon.ID = nil
	return &anon
}

func (g *rpcGate) forward(in <-chan raft.RPC) {
	for {
		select {
		case <-g.stop:
			return
		case rpc := <-in:
			if err := g.refusal(rpc.Command); err != nil {
				refuse(rpc, err)
				continue
			}
			rpc.Command = anonymousVote(rpc.Command)
			select {
			case g.out <- rpc:
			case <-g.stop:
				refuse(rpc, raft.ErrRaftShutdown)
				return
			}
		}
	}
}

// progressTransport wraps a raft.Transport to observe successful outbound
// AppendEntries and InstallSnapshot acknowledgements per peer.
type progressTransport struct {
	base    raft.Transport
	tracker *progressTracker
	gate    *rpcGate
}

type progressPreVoteTransport struct {
	*progressTransport
	preVote raft.WithPreVote
}

func wrapProgressTransport(base raft.Transport, gate *rpcGate) (*progressTracker, raft.Transport) {
	tr := newProgressTracker()
	pt := &progressTransport{base: base, tracker: tr, gate: gate}
	if pv, ok := base.(raft.WithPreVote); ok {
		return tr, &progressPreVoteTransport{progressTransport: pt, preVote: pv}
	}
	return tr, pt
}

func (p *progressTransport) Consumer() <-chan raft.RPC {
	g := p.gate
	g.once.Do(func() {
		g.out = make(chan raft.RPC)
		go g.forward(p.base.Consumer())
	})
	return g.out
}

func (p *progressTransport) LocalAddr() raft.ServerAddress {
	return p.base.LocalAddr()
}

func (p *progressTransport) AppendEntriesPipeline(id raft.ServerID, target raft.ServerAddress) (raft.AppendPipeline, error) {
	pipe, err := p.base.AppendEntriesPipeline(id, target)
	if err != nil {
		return nil, err
	}
	return newProgressPipeline(pipe, id, p.tracker), nil
}

func (p *progressTransport) AppendEntries(id raft.ServerID, target raft.ServerAddress, args *raft.AppendEntriesRequest, resp *raft.AppendEntriesResponse) error {
	err := p.base.AppendEntries(id, target, args, resp)
	if err == nil {
		p.tracker.recordContact(id)
	}
	if err == nil && resp != nil && resp.Success {
		p.tracker.recordAppend(id, args)
	}
	return err
}

func (p *progressTransport) RequestVote(id raft.ServerID, target raft.ServerAddress, args *raft.RequestVoteRequest, resp *raft.RequestVoteResponse) error {
	return p.base.RequestVote(id, target, args, resp)
}

func (p *progressTransport) InstallSnapshot(id raft.ServerID, target raft.ServerAddress, args *raft.InstallSnapshotRequest, resp *raft.InstallSnapshotResponse, data io.Reader) error {
	err := p.base.InstallSnapshot(id, target, args, resp, data)
	if err == nil {
		p.tracker.recordContact(id)
	}
	if err == nil && resp != nil && resp.Success && args != nil {
		p.tracker.recordIndex(id, args.LastLogIndex)
	}
	return err
}

func (p *progressTransport) EncodePeer(id raft.ServerID, addr raft.ServerAddress) []byte {
	return p.base.EncodePeer(id, addr)
}

func (p *progressTransport) DecodePeer(buf []byte) raft.ServerAddress {
	return p.base.DecodePeer(buf)
}

func (p *progressTransport) SetHeartbeatHandler(cb func(rpc raft.RPC)) {
	if cb == nil {
		p.base.SetHeartbeatHandler(nil)
		return
	}
	p.base.SetHeartbeatHandler(func(rpc raft.RPC) {
		if err := p.gate.refusal(rpc.Command); err != nil {
			refuse(rpc, err)
			return
		}
		cb(rpc)
	})
}

func (p *progressTransport) TimeoutNow(id raft.ServerID, target raft.ServerAddress, args *raft.TimeoutNowRequest, resp *raft.TimeoutNowResponse) error {
	return p.base.TimeoutNow(id, target, args, resp)
}

func (p *progressTransport) Close() error {
	if cl, ok := p.base.(raft.WithClose); ok {
		return cl.Close()
	}
	return nil
}

func (p *progressPreVoteTransport) RequestPreVote(id raft.ServerID, target raft.ServerAddress, args *raft.RequestPreVoteRequest, resp *raft.RequestPreVoteResponse) error {
	return p.preVote.RequestPreVote(id, target, args, resp)
}

type progressPipeline struct {
	base    raft.AppendPipeline
	id      raft.ServerID
	tracker *progressTracker
	doneCh  chan raft.AppendFuture
	stopCh  chan struct{}
	once    sync.Once
}

func newProgressPipeline(base raft.AppendPipeline, id raft.ServerID, tracker *progressTracker) *progressPipeline {
	p := &progressPipeline{
		base:    base,
		id:      id,
		tracker: tracker,
		doneCh:  make(chan raft.AppendFuture, 16),
		stopCh:  make(chan struct{}),
	}
	go p.forward()
	return p
}

func (p *progressPipeline) forward() {
	src := p.base.Consumer()
	for {
		select {
		case <-p.stopCh:
			return
		case f, ok := <-src:
			if !ok {
				return
			}
			if f.Error() == nil {
				p.tracker.recordContact(p.id)
				if resp := f.Response(); resp != nil && resp.Success {
					p.tracker.recordAppend(p.id, f.Request())
				}
			}
			select {
			case p.doneCh <- f:
			case <-p.stopCh:
				return
			}
		}
	}
}

func (p *progressPipeline) AppendEntries(args *raft.AppendEntriesRequest, resp *raft.AppendEntriesResponse) (raft.AppendFuture, error) {
	return p.base.AppendEntries(args, resp)
}

func (p *progressPipeline) Consumer() <-chan raft.AppendFuture {
	return p.doneCh
}

func (p *progressPipeline) Close() error {
	p.once.Do(func() {
		close(p.stopCh)
	})
	return p.base.Close()
}
