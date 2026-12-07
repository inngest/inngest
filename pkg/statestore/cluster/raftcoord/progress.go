package raftcoord

import (
	"io"
	"sync"

	"github.com/hashicorp/raft"
)

// progressTracker records the highest Raft log/snapshot index acknowledged by
// each peer through outbound replication RPCs on the leader.
type progressTracker struct {
	mu      sync.Mutex
	matched map[raft.ServerID]uint64
	changed chan struct{}
}

func newProgressTracker() *progressTracker {
	return &progressTracker{
		matched: make(map[raft.ServerID]uint64),
		changed: make(chan struct{}),
	}
}

func (t *progressTracker) resetPeer(id raft.ServerID) {
	t.mu.Lock()
	delete(t.matched, id)
	t.mu.Unlock()
}

func (t *progressTracker) clearMatched() {
	t.mu.Lock()
	clear(t.matched)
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

// progressTransport wraps a raft.Transport to observe successful outbound
// AppendEntries and InstallSnapshot acknowledgements per peer.
type progressTransport struct {
	base    raft.Transport
	tracker *progressTracker
}

type progressPreVoteTransport struct {
	*progressTransport
	preVote raft.WithPreVote
}

func wrapProgressTransport(base raft.Transport) (*progressTracker, raft.Transport) {
	tr := newProgressTracker()
	pt := &progressTransport{base: base, tracker: tr}
	if pv, ok := base.(raft.WithPreVote); ok {
		return tr, &progressPreVoteTransport{progressTransport: pt, preVote: pv}
	}
	return tr, pt
}

func (p *progressTransport) Consumer() <-chan raft.RPC {
	return p.base.Consumer()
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
	p.base.SetHeartbeatHandler(cb)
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
