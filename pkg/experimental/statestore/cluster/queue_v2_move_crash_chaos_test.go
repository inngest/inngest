package cluster

import (
	"context"
	"encoding/binary"
	"errors"
	"fmt"
	"log/slog"
	"math/rand/v2"
	"os"
	"slices"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/cockroachdb/pebble/v2/vfs"
	"github.com/inngest/inngest/pkg/experimental/statestore/cluster/tcp"
	"github.com/inngest/inngest/pkg/experimental/statestore/partition"
	stqueue "github.com/inngest/inngest/pkg/experimental/statestore/queue"
	"github.com/inngest/inngest/pkg/experimental/statestore/queue/coldstore"
	"github.com/stretchr/testify/require"
)

// ---- fault-injecting transport ---------------------------------------------

type qv2ChaosFaultNet struct {
	mu      sync.RWMutex
	blocked map[string]bool // node id or "a>b"
	addrID  map[string]string
}

func (n *qv2ChaosFaultNet) isBlocked(from, addr string) bool {
	n.mu.RLock()
	defer n.mu.RUnlock()
	to := n.addrID[addr]
	return n.blocked[from] || n.blocked[to] || n.blocked[from+">"+to]
}

func (n *qv2ChaosFaultNet) set(k string, v bool) {
	n.mu.Lock()
	n.blocked[k] = v
	n.mu.Unlock()
}

var errQV2ChaosDrop = errors.New("injected chaos transport failure")

type qv2ChaosTransport struct {
	*tcp.Transport
	id       string
	net      *qv2ChaosFaultNet
	dropResp float64
}

func (t *qv2ChaosTransport) pre(addr string) error {
	if t.net.isBlocked(t.id, addr) {
		return errQV2ChaosDrop
	}
	return nil
}

func (t *qv2ChaosTransport) trace(m uint8, t0 time.Time, n, rn int, e error) {
	if t.id == "ctrl" && os.Getenv("QV2_CHAOS_TRACE") != "" && m >= 160 {
		fmt.Printf("CTRLRPC %s msg=%d dur=%v req=%d resp=%d err=%v\n", time.Now().Format("05.000"), m, time.Since(t0).Round(time.Millisecond), n, rn, e)
	}
}

func (t *qv2ChaosTransport) post(addr string, e error) error {
	if e == nil && (t.net.isBlocked(t.id, addr) || (t.dropResp > 0 && rand.Float64() < t.dropResp)) {
		return errQV2ChaosDrop
	}
	return e
}

func (t *qv2ChaosTransport) Call(ctx context.Context, a string, m uint8, p []byte) (uint8, []byte, error) {
	if e := t.pre(a); e != nil {
		return 0, nil, e
	}
	t0 := time.Now()
	r, b, e := t.Transport.Call(ctx, a, m, p)
	t.trace(m, t0, len(p), len(b), e)
	return r, b, t.post(a, e)
}

func (t *qv2ChaosTransport) CallBulk(ctx context.Context, a string, m uint8, p []byte) (uint8, []byte, error) {
	if e := t.pre(a); e != nil {
		return 0, nil, e
	}
	t0 := time.Now()
	r, b, e := t.Transport.CallBulk(ctx, a, m, p)
	t.trace(m, t0, len(p), len(b), e)
	return r, b, t.post(a, e)
}

func (t *qv2ChaosTransport) CallKeyed(ctx context.Context, a string, k uint64, m uint8, p []byte) (uint8, []byte, error) {
	if e := t.pre(a); e != nil {
		return 0, nil, e
	}
	t0 := time.Now()
	r, b, e := t.Transport.CallKeyed(ctx, a, k, m, p)
	t.trace(m, t0, len(p), len(b), e)
	return r, b, t.post(a, e)
}

func (t *qv2ChaosTransport) CallBulkKeyed(ctx context.Context, a string, k uint64, m uint8, p []byte) (uint8, []byte, error) {
	if e := t.pre(a); e != nil {
		return 0, nil, e
	}
	t0 := time.Now()
	r, b, e := t.Transport.CallBulkKeyed(ctx, a, k, m, p)
	t.trace(m, t0, len(p), len(b), e)
	return r, b, t.post(a, e)
}

func (t *qv2ChaosTransport) CallKeyedOrdered(ctx context.Context, a string, k uint64, m uint8, p []byte, f func()) (uint8, []byte, error) {
	if e := t.pre(a); e != nil {
		if f != nil {
			f()
		}
		return 0, nil, e
	}
	r, b, e := t.Transport.CallKeyedOrdered(ctx, a, k, m, p, f)
	return r, b, t.post(a, e)
}

func (t *qv2ChaosTransport) CallBulkKeyedOrdered(ctx context.Context, a string, k uint64, m uint8, p []byte, f func()) (uint8, []byte, error) {
	if e := t.pre(a); e != nil {
		if f != nil {
			f()
		}
		return 0, nil, e
	}
	r, b, e := t.Transport.CallBulkKeyedOrdered(ctx, a, k, m, p, f)
	return r, b, t.post(a, e)
}

func (t *qv2ChaosTransport) CallBulkPooled(ctx context.Context, a string, m uint8, p []byte) (uint8, []byte, func(), error) {
	if e := t.pre(a); e != nil {
		return 0, nil, nil, e
	}
	r, b, rel, e := t.Transport.CallBulkPooled(ctx, a, m, p)
	if pe := t.post(a, e); pe != nil {
		if e == nil && rel != nil {
			rel()
		}
		return 0, nil, nil, pe
	}
	return r, b, rel, nil
}

// ---- chaos cluster harness -------------------------------------------------

type qv2ChaosCluster struct {
	*qv2CrashCluster
	net   *qv2ChaosFaultNet
	parts int
}

func newQV2ChaosCluster(t *testing.T, shards, parts int, dropResp float64) *qv2ChaosCluster {
	t.Helper()
	clk := newOffsetWallClock()
	leaseTTL, drift := 800*time.Millisecond, 50*time.Millisecond
	coord := NewMemCoordinatorWithConfig(MemCoordinatorConfig{
		Clock:      clk,
		LeaderID:   "l",
		LeaderAddr: "l",
		LeaseTTL:   leaseTTL,
		MaxDrift:   drift,
	})
	nt := &qv2ChaosFaultNet{blocked: map[string]bool{}, addrID: map[string]string{}}
	cc := &qv2CrashCluster{
		t:           t,
		clk:         clk,
		coord:       coord,
		nodes:       map[string]*Node{},
		addrs:       map[string]string{},
		azs:         map[string]string{},
		dataDirs:    map[string]string{},
		pebbleFS:    map[string]*vfs.MemFS{},
		bootSeq:     map[string]int{},
		transports:  map[string]*tcp.Transport{},
		handlerMu:   &sync.RWMutex{},
		handlers:    map[string]Handler{},
		closedNodes: map[string]bool{},
	}
	var rows []NodeRow
	for i := range 3 {
		id := fmt.Sprintf("n%d", i+1)
		cc.nodeOrder = append(cc.nodeOrder, id)
		cc.azs[id] = "az" + id
		cc.dataDirs[id] = t.TempDir()
		cc.pebbleFS[id] = vfs.NewCrashableMem()
		cc.bootSeq[id] = 1
		tr := tcp.New(tcp.Config{ControlStreamsPerNode: 2, BulkStreamsPerNode: 2})
		addr, err := tr.Listen("127.0.0.1:0", func(ctx context.Context, m uint8, p []byte) (uint8, []byte, error) {
			cc.handlerMu.RLock()
			h := cc.handlers[id]
			cc.handlerMu.RUnlock()
			if h == nil || nt.isBlocked(id, "") {
				return 0, nil, ErrPeerUnavailable
			}
			return h(ctx, m, p)
		})
		require.NoError(t, err)
		cc.transports[id], cc.addrs[id] = tr, addr
		nt.mu.Lock()
		nt.addrID[addr] = id
		nt.mu.Unlock()
		rows = append(rows, NodeRow{ID: id, Addr: addr, AZ: cc.azs[id], BootID: id + "-boot-1", Voter: true})
	}
	cc.ctx, cc.cancel = context.WithCancel(context.Background())
	_, err := coord.Propose(cc.ctx, Command{
		Type:                CmdInit,
		Nodes:               rows,
		RF:                  3,
		NumQueueShards:      shards,
		QueuePartitionCount: parts,
		LeaseTTLMS:          leaseTTL.Milliseconds(),
		MaxDriftMS:          drift.Milliseconds(),
	})
	require.NoError(t, err)
	cc.clientTr = tcp.New(tcp.Config{ControlStreamsPerNode: 2, BulkStreamsPerNode: 2})
	cc.ctrl = NewController(coord, ControllerConfig{
		Clock:               clk,
		LeaseTTL:            leaseTTL,
		MaxDrift:            drift,
		StepInterval:        50 * time.Millisecond,
		Transport:           &qv2ChaosTransport{Transport: cc.clientTr, id: "ctrl", net: nt},
		Logger:              qv2ChaosLogger(t),
		PartitionMoveConfig: PartitionMoveConfig{SnapChunkBytes: 32 << 10, TailFetchBytes: 64 << 10},
	})
	cc.mutateNodeCfg = func(id string, c *NodeConfig) {
		c.Transport = &qv2ChaosTransport{Transport: cc.transports[id], id: id, net: nt}
		c.QueueDirectColdLeadMS = 1500
		c.QueueMaintInterval = 200 * time.Millisecond
		c.QueueMaxSegmentsPerSST = 4
		c.Logger = qv2ChaosLogger(t)
	}
	for _, id := range cc.nodeOrder {
		n, err := NewNode(cc.buildNodeConfig(id, 60*time.Millisecond))
		require.NoError(t, err)
		cc.closedMu.Lock()
		cc.nodes[id] = n
		cc.closedMu.Unlock()
		cc.handlerMu.Lock()
		cc.handlers[id] = n.HandleRPC
		cc.handlerMu.Unlock()
	}
	for _, id := range cc.nodeOrder {
		require.NoError(t, cc.nodes[id].Start(cc.ctx))
	}
	cc.waitAllOpenAndSynced(20 * time.Second)
	var seeds []string
	for _, id := range cc.nodeOrder {
		seeds = append(seeds, cc.addrs[id])
	}
	cl, err := NewClient(ClientConfig{
		Transport:    &qv2ChaosTransport{Transport: cc.clientTr, id: "client", net: nt, dropResp: dropResp},
		Seeds:        seeds,
		Clock:        clk,
		MaxRetries:   12,
		RetryBackoff: 15 * time.Millisecond,
	})
	require.NoError(t, err)
	cc.client = cl
	t.Cleanup(cc.close)
	return &qv2ChaosCluster{qv2CrashCluster: cc, net: nt, parts: parts}
}

// ---- oracle model ----------------------------------------------------------

const (
	qv2ChaosNo = iota
	qv2ChaosMaybe
	qv2ChaosYes
)

type qv2ChaosItem struct {
	mu         sync.Mutex
	id         string
	key        stqueue.ItemKey
	ptr        stqueue.PointerKey
	grp        [16]byte
	enq        int
	atMS       int64
	ackAt      time.Time // time that a successful ack returned
	ackMaybe   bool
	cancelAt   time.Time
	cancelTry  bool
	verAcked   uint32 // highest version whose requeue returned success
	verMax     uint32 // highest version that was sent
	verAckedAt time.Time
	deliv      int
	holdUntil  time.Time // confirmed lease of a live worker
	holder     int64
	hist       []string
}

func (it *qv2ChaosItem) logf(f string, a ...any) {
	it.hist = append(it.hist, time.Now().Format("05.000")+" "+fmt.Sprintf(f, a...))
}

type qv2ChaosModel struct {
	mu    sync.Mutex
	items map[string]*qv2ChaosItem
	list  []*qv2ChaosItem
	viol  []string
	c     struct {
		enq, enqUnk, deliv, ack, ackUnk, ackInvalid, req, reqUnk, cancel, commit, commitUnk, confirmInvalid, extInvalid, claimErr, abandon atomic.Int64
	}
	lat struct {
		sync.Mutex
		enq, ack []time.Duration
	}
}

func (m *qv2ChaosModel) add(it *qv2ChaosItem) {
	m.mu.Lock()
	m.items[it.id] = it
	m.list = append(m.list, it)
	m.mu.Unlock()
}

func (m *qv2ChaosModel) get(id string) *qv2ChaosItem {
	m.mu.Lock()
	defer m.mu.Unlock()
	return m.items[id]
}

func (m *qv2ChaosModel) violate(it *qv2ChaosItem, f string, a ...any) {
	s := fmt.Sprintf(f, a...) + " item=" + it.id + " hist=[" + strings.Join(it.hist, "; ") + "]"
	m.mu.Lock()
	m.viol = append(m.viol, s)
	m.mu.Unlock()
}

func qv2ChaosPayload(id string, ver uint32, n int) []byte {
	b := make([]byte, 4+len(id)+n)
	binary.BigEndian.PutUint32(b, ver)
	copy(b[4:], id)
	for i := 4 + len(id); i < len(b); i++ {
		b[i] = byte(ver)*31 + byte(i)
	}
	return b
}

var qv2ChaosHoldSeq atomic.Int64

func qv2ChaosMaybeLegacyToken(tok stqueue.LogicalLeaseToken, legacy bool) stqueue.LogicalLeaseToken {
	if legacy {
		return stqueue.LogicalLeaseToken{}
	}
	return tok
}

func qv2ChaosDefiniteAckFail(err error) bool {
	return errors.Is(err, stqueue.ErrInvalidLease) || errors.Is(err, stqueue.ErrNotFound)
}

// onDeliver checks one claimed item. sent is the time before the claim call.
func (m *qv2ChaosModel) onDeliver(ci *stqueue.ClaimedItem, sent time.Time, nowMS int64) *qv2ChaosItem {
	it := m.get(string(ci.ItemID))
	if it == nil {
		m.mu.Lock()
		m.viol = append(m.viol, "unknown item delivered "+string(ci.ItemID))
		m.mu.Unlock()
		return nil
	}
	it.mu.Lock()
	defer it.mu.Unlock()
	it.deliv++
	m.c.deliv.Add(1)
	ver := binary.BigEndian.Uint32(ci.Payload)
	it.logf("deliver v%d tok=%d/%d/%x", ver, ci.LogicalToken.PartitionID, ci.LogicalToken.OwnershipEpoch, ci.LogicalToken.Token)
	want := qv2ChaosPayload(it.id, ver, len(ci.Payload)-4-len(it.id))
	if !slices.Equal(want, ci.Payload) {
		m.violate(it, "CORRUPT PAYLOAD")
	}
	if !it.ackAt.IsZero() && it.ackAt.Before(sent) {
		m.violate(it, "DELIVERED AFTER ACKED ACK")
	}
	if !it.cancelAt.IsZero() && it.cancelAt.Before(sent) {
		m.violate(it, "DELIVERED AFTER ACKED CANCEL")
	}
	if ver < it.verAcked && it.verAckedAt.Before(sent) {
		m.violate(it, "STALE PAYLOAD v%d < acked v%d", ver, it.verAcked)
	}
	if ver > it.verMax {
		m.violate(it, "FUTURE PAYLOAD v%d", ver)
	}
	if ci.AtMS > nowMS+60 {
		m.violate(it, "EARLY at=%d now=%d", ci.AtMS, nowMS)
	}
	return it
}

func qv2ChaosLogger(t *testing.T) *slog.Logger {
	p := os.Getenv("QV2_CHAOS_LOG")
	if p == "" {
		return slog.New(slog.DiscardHandler)
	}
	f, err := os.OpenFile(p, os.O_CREATE|os.O_APPEND|os.O_WRONLY, 0o600)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = f.Close() })
	return slog.New(slog.NewTextHandler(f, &slog.HandlerOptions{Level: slog.LevelInfo}))
}

func (c *qv2ChaosCluster) dump(t *testing.T, tag string) {
	tb := c.coord.Table()
	for _, s := range tb.QueueShardIDs {
		row, _ := tb.Shard(s)
		out := fmt.Sprintf("%s STATE %s g%d pri=%s term=%d minC=%d insync=%v exp=%v |", time.Now().Format("05.000"), tag, s, row.Primary, row.Term, row.MinCommittedTerm, row.InSync, row.Expanding)
		c.closedMu.Lock()
		for _, id := range c.nodeOrder {
			n := c.nodes[id]
			if n == nil {
				out += " " + id + "=down"
				continue
			}
			rep, g := n.Replica(s), n.QueueGroup(s)
			if rep == nil || g == nil {
				out += " " + id + "=unmounted"
				continue
			}
			out += fmt.Sprintf(" %s=%v open=%v catchup=%v fenced=%v com=%d app=%d dur=%d unhealthy=%v;", id, rep.Mode(), rep.IsOpen(), rep.NeedsCatchup(), g.IsFenced(), g.rt.CommittedLSN(), g.rt.AppliedLSN(), g.rt.DurableLSN(), g.UnhealthyError())
		}
		c.closedMu.Unlock()
		t.Log(out)
	}
	for _, p := range tb.Partitions {
		if p.Migration != nil || !p.OwnerActivated {
			t.Logf("  STATE part %+v mig=%+v", p, p.Migration)
		}
	}
}

func runQV2MoveCrashChaos(t *testing.T, seed uint64, dur time.Duration, legacyTok bool, faults string) {
	c := newQV2ChaosCluster(t, 2, 4, 0.004)
	c.ctrl.Start(c.ctx)
	t.Cleanup(c.ctrl.Stop)
	m := &qv2ChaosModel{items: map[string]*qv2ChaosItem{}}
	ctx := c.ctx
	tbl := c.coord.Table()
	var ptrs []stqueue.PointerKey
	for i := range 24 {
		ptrs = append(ptrs, makeQueuePointerForGroup(makeQueueV2Scope16(0xC0+seed, uint64(i+1)), uint64(i%3+1), uint64(i+1)))
	}
	stop := make(chan struct{})
	var wg sync.WaitGroup
	var seq atomic.Int64
	newItem := func(r *rand.Rand, ptr stqueue.PointerKey) (*qv2ChaosItem, stqueue.EnqueueReq) {
		n := seq.Add(1)
		id := fmt.Sprintf("j%d-%d", seed, n)
		at := c.clk.NowMS()
		switch r.IntN(10) {
		case 0, 1:
			at += int64(r.IntN(600))
		case 2, 3:
			at += 1600 + int64(r.IntN(3500))
		}
		it := &qv2ChaosItem{id: id, key: stqueue.HashItemID([]byte(id)), ptr: ptr, grp: makeQueueV2Scope16(0x900000+seed, uint64(n)), atMS: at, verMax: 1}
		it.logf("new at=+%d", at-c.clk.NowMS())
		m.add(it)
		return it, stqueue.EnqueueReq{Pointer: ptr, ItemID: []byte(id), GroupID: it.grp, AtMS: at, Payload: qv2ChaosPayload(id, 1, 40+r.IntN(1500))}
	}
	noteEnq := func(it *qv2ChaosItem, err error) {
		it.mu.Lock()
		defer it.mu.Unlock()
		switch {
		case err == nil || errors.Is(err, stqueue.ErrDuplicateItem):
			it.enq = qv2ChaosYes
			it.logf("enq ok(%v)", err)
			m.c.enq.Add(1)
		default:
			if it.enq == qv2ChaosNo {
				it.enq = qv2ChaosMaybe
			}
			it.logf("enq err %v", err)
			m.c.enqUnk.Add(1)
		}
	}
	const producers = 6
	for p := range producers {
		wg.Add(1)
		go func() {
			defer wg.Done()
			r := rand.New(rand.NewPCG(seed, uint64(p)))
			for {
				select {
				case <-stop:
					return
				default:
				}
				cctx, cc := context.WithTimeout(ctx, 5*time.Second)
				t0 := time.Now()
				if r.IntN(3) == 0 {
					var its []*qv2ChaosItem
					var reqs []stqueue.EnqueueReq
					for range 2 + r.IntN(12) {
						it, rq := newItem(r, ptrs[r.IntN(len(ptrs))])
						its, reqs = append(its, it), append(reqs, rq)
					}
					res, err := c.client.QueueEnqueueBatch(cctx, reqs)
					for i, it := range its {
						e := err
						if i < len(res) {
							e = res[i].Err
						} else if e == nil {
							e = errors.New("no result")
						}
						noteEnq(it, e)
					}
				} else {
					it, rq := newItem(r, ptrs[r.IntN(len(ptrs))])
					var err error
					for range 4 {
						_, err = c.client.QueueEnqueue(cctx, rq)
						noteEnq(it, err)
						if err == nil || errors.Is(err, stqueue.ErrDuplicateItem) || cctx.Err() != nil {
							break
						}
					}
					if err == nil {
						m.lat.Lock()
						m.lat.enq = append(m.lat.enq, time.Since(t0))
						m.lat.Unlock()
					}
				}
				cc()
				time.Sleep(time.Duration(5+r.IntN(20)) * time.Millisecond)
			}
		}()
	}

	// Background canceller exercising both CancelItem and CancelGroup.
	wg.Add(1)
	go func() {
		defer wg.Done()
		r := rand.New(rand.NewPCG(seed, 777))
		for {
			select {
			case <-stop:
				return
			case <-time.After(15 * time.Millisecond):
			}
			m.mu.Lock()
			var it *qv2ChaosItem
			if n := len(m.list); n > 0 {
				it = m.list[max(0, n-1-r.IntN(min(n, 200)))]
			}
			m.mu.Unlock()
			if it == nil {
				continue
			}
			it.mu.Lock()
			if it.cancelTry || it.enq != qv2ChaosYes {
				it.mu.Unlock()
				continue
			}
			it.cancelTry = true
			it.logf("cancel sent")
			it.mu.Unlock()
			cctx, cc := context.WithTimeout(ctx, 5*time.Second)
			var err error
			if r.IntN(2) == 0 {
				err = c.client.QueueCancelItem(cctx, stqueue.CancelItemReq{Pointer: it.ptr, ItemIDHash: it.key, GroupID: it.grp})
			} else {
				err = c.client.QueueCancelGroup(cctx, stqueue.CancelGroupReq{GroupID: it.grp, GroupScope: it.ptr.Scope.L4})
			}
			cc()
			it.mu.Lock()
			it.logf("cancel -> %v", err)
			if err == nil {
				it.cancelAt = time.Now()
				m.c.cancel.Add(1)
			}
			it.mu.Unlock()
		}
	}()

	const ttl = 4000
	process := func(r *rand.Rand, items []stqueue.ClaimedItem, sent time.Time, drain bool) {
		type live struct {
			it  *qv2ChaosItem
			ci  *stqueue.ClaimedItem
			hid int64
		}
		var ls []live
		var creqs []stqueue.ConfirmLeaseReq
		for i := range items {
			it := m.onDeliver(&items[i], sent, c.clk.NowMS())
			if it == nil {
				continue
			}
			ls = append(ls, live{it, &items[i], qv2ChaosHoldSeq.Add(1)})
			creqs = append(creqs, stqueue.ConfirmLeaseReq{
				ItemIDHash:   items[i].ItemIDHash,
				LeaseToken:   items[i].LeaseToken,
				LogicalToken: qv2ChaosMaybeLegacyToken(items[i].LogicalToken, legacyTok),
				LeaseTTLMS:   ttl,
				ClientID:     "w",
			})
		}
		if len(ls) == 0 {
			return
		}
		confSent := time.Now()
		cctx, cc := context.WithTimeout(ctx, 3*time.Second)
		cres, cerr := c.client.QueueConfirmLeaseBatch(cctx, stqueue.ConfirmLeaseBatchReq{Items: creqs})
		cc()
		for i, l := range ls {
			err := cerr
			if i < len(cres.Results) {
				err = cres.Results[i].Err
			}
			l.it.mu.Lock()
			l.it.logf("confirm h%d -> %v", l.hid, err)
			if err != nil {
				if qv2ChaosDefiniteAckFail(err) {
					m.c.confirmInvalid.Add(1)
				}
				l.it.mu.Unlock()
				continue
			}
			if l.it.holder != 0 && l.it.holder != l.hid && l.it.holdUntil.After(time.Now()) && l.it.holdUntil.After(confSent.Add(300*time.Millisecond)) {
				m.violate(l.it, "TWO LIVE CONFIRMED LEASES h%d h%d", l.it.holder, l.hid)
			}
			l.it.holder, l.it.holdUntil = l.hid, confSent.Add(ttl*time.Millisecond)
			l.it.mu.Unlock()

			if !drain {
				time.Sleep(time.Duration(r.IntN(12)) * time.Millisecond)
			}
			release := func() {
				if l.it.holder == l.hid {
					l.it.holder = 0
				}
			}
			act := r.IntN(20)
			if drain {
				act = 19
			}
			tok := qv2ChaosMaybeLegacyToken(l.ci.LogicalToken, legacyTok)
			if act == 0 { // abandon: lease must expire and item must be redelivered
				m.c.abandon.Add(1)
				l.it.mu.Lock()
				release()
				l.it.logf("abandon")
				l.it.mu.Unlock()
				continue
			}
			if act <= 3 {
				cctx, cc := context.WithTimeout(ctx, 3*time.Second)
				t1 := time.Now()
				_, err := c.client.QueueExtendLease(cctx, stqueue.ExtendLeaseReq{
					ItemIDHash:    l.ci.ItemIDHash,
					LeaseToken:    l.ci.LeaseToken,
					LogicalToken:  tok,
					NewLeaseTTLMS: ttl,
					ClientID:      "w",
				})
				cc()
				l.it.mu.Lock()
				l.it.logf("extend h%d -> %v", l.hid, err)
				if err == nil && l.it.holder == l.hid {
					l.it.holdUntil = t1.Add(ttl * time.Millisecond)
				} else if qv2ChaosDefiniteAckFail(err) {
					m.c.extInvalid.Add(1)
				}
				l.it.mu.Unlock()
			}
			switch {
			case act >= 4 && act <= 6: // requeue with a new payload version
				l.it.mu.Lock()
				ver := l.it.verMax + 1
				l.it.verMax = ver
				release()
				at := c.clk.NowMS() + int64(r.IntN(2500))
				l.it.logf("requeue h%d v%d sent", l.hid, ver)
				l.it.mu.Unlock()
				cctx, cc := context.WithTimeout(ctx, 4*time.Second)
				err := c.client.QueueRequeue(cctx, stqueue.RequeueReq{
					ItemIDHash:     l.ci.ItemIDHash,
					LeaseToken:     l.ci.LeaseToken,
					LogicalToken:   tok,
					NewAtMS:        at,
					Payload:        qv2ChaosPayload(l.it.id, ver, 40+r.IntN(1500)),
					ReplacePayload: true,
					ClientID:       "w",
				})
				cc()
				l.it.mu.Lock()
				l.it.logf("requeue h%d v%d -> %v", l.hid, ver, err)
				if err == nil {
					m.c.req.Add(1)
					if ver > l.it.verAcked {
						l.it.verAcked, l.it.verAckedAt = ver, time.Now()
					}
				} else {
					m.c.reqUnk.Add(1)
				}
				l.it.mu.Unlock()
			case act >= 7 && act <= 9: // commit lease with a follow-up item
				nx, rq := newItem(r, l.it.ptr)
				l.it.mu.Lock()
				release()
				l.it.logf("commit h%d next=%s sent", l.hid, nx.id)
				l.it.mu.Unlock()
				cctx, cc := context.WithTimeout(ctx, 4*time.Second)
				_, err := c.client.QueueCommitLease(cctx, stqueue.CommitLeaseReq{
					Ack: stqueue.AckLeaseReq{
						ItemIDHash:       l.ci.ItemIDHash,
						LeaseToken:       l.ci.LeaseToken,
						LogicalToken:     tok,
						ClientID:         "w",
						IdempotencyTTLMS: 60_000,
					},
					Next: []stqueue.EnqueueReq{rq},
				})
				cc()
				l.it.mu.Lock()
				l.it.logf("commit h%d -> %v", l.hid, err)
				if err == nil {
					l.it.ackAt = time.Now()
					m.c.commit.Add(1)
				} else if !qv2ChaosDefiniteAckFail(err) {
					l.it.ackMaybe = true
					m.c.commitUnk.Add(1)
				} else {
					m.c.ackInvalid.Add(1)
				}
				l.it.mu.Unlock()
				nx.mu.Lock()
				if err == nil {
					nx.enq = qv2ChaosYes
					nx.logf("next ok of %s", l.it.id)
				} else {
					nx.enq = qv2ChaosMaybe
					nx.logf("next of %s err %v", l.it.id, err)
				}
				nx.mu.Unlock()
			default:
				l.it.mu.Lock()
				l.it.logf("ack h%d sent", l.hid)
				l.it.mu.Unlock()
				t1 := time.Now()
				cctx, cc := context.WithTimeout(ctx, 4*time.Second)
				req := stqueue.AckLeaseReq{
					ItemIDHash:       l.ci.ItemIDHash,
					LeaseToken:       l.ci.LeaseToken,
					LogicalToken:     tok,
					ClientID:         "w",
					IdempotencyTTLMS: 60_000,
				}
				var err error
				if r.IntN(2) == 0 {
					err = c.client.QueueAckLease(cctx, req)
				} else {
					var br stqueue.AckLeaseBatchResp
					br, err = c.client.QueueAckLeaseBatch(cctx, stqueue.AckLeaseBatchReq{Items: []stqueue.AckLeaseReq{req}})
					if len(br.Results) == 1 {
						err = br.Results[0].Err
					}
				}
				cc()
				l.it.mu.Lock()
				release()
				l.it.logf("ack h%d -> %v", l.hid, err)
				if err == nil {
					l.it.ackAt = time.Now()
					m.c.ack.Add(1)
				} else if !qv2ChaosDefiniteAckFail(err) {
					l.it.ackMaybe = true
					m.c.ackUnk.Add(1)
				} else {
					// A retry after a lost response can see an invalid lease.
					l.it.ackMaybe = true
					m.c.ackInvalid.Add(1)
				}
				l.it.mu.Unlock()
				if err == nil {
					m.lat.Lock()
					m.lat.ack = append(m.lat.ack, time.Since(t1))
					m.lat.Unlock()
				}
			}
		}
	}

	for w := range 10 {
		wg.Add(1)
		go func() {
			defer wg.Done()
			r := rand.New(rand.NewPCG(seed, 1000+uint64(w)))
			var owner [16]byte
			binary.BigEndian.PutUint64(owner[:], uint64(w+1))
			var cs uint64
			for {
				select {
				case <-stop:
					return
				default:
				}
				cctx, cc := context.WithTimeout(ctx, 3*time.Second)
				sent := time.Now()
				var items []stqueue.ClaimedItem
				var err error
				if w%2 == 0 {
					nid := c.nodeOrder[r.IntN(3)]
					cs++
					var resp stqueue.ClaimWorkNodeResp
					resp, err = c.client.QueueClaimWorkNode(cctx, nid, stqueue.ClaimWorkNodeReq{
						OwnerID:     owner,
						Seq:         cs,
						ClientID:    "w",
						MaxItems:    4,
						LeaseTTLMS:  2000,
						Provisional: true,
						MaxWait:     200 * time.Millisecond,
					})
					items = resp.Resp.Items
				} else {
					var resp stqueue.ClaimBatchResp
					resp, err = c.client.QueueClaimBatch(cctx, stqueue.ClaimBatchReq{
						Pointer:     ptrs[r.IntN(len(ptrs))],
						MaxItems:    4,
						LeaseTTLMS:  2000,
						Provisional: true,
						ClientID:    "w",
					})
					items = resp.Items
				}
				cc()
				if err != nil {
					m.c.claimErr.Add(1)
					time.Sleep(10 * time.Millisecond)
					continue
				}
				process(r, items, sent, false)
				if len(items) == 0 {
					time.Sleep(3 * time.Millisecond)
				}
			}
		}()
	}

	// Fault injection loop: crashes, network isolations/asymmetric cuts, and live partition moves.
	var flog []string
	r := rand.New(rand.NewPCG(seed, 4242))
	moves := 0
	end := time.Now().Add(dur)
	for time.Now().Before(end) {
		time.Sleep(time.Duration(500+r.IntN(1200)) * time.Millisecond)
		cur := c.coord.Table()
		sid := cur.QueueShardIDs[r.IntN(len(cur.QueueShardIDs))]
		sr, _ := cur.Shard(sid)
		pri := sr.Primary
		victim := pri
		if r.IntN(3) == 0 || victim == "" {
			victim = c.nodeOrder[r.IntN(3)]
		}
		if strings.Contains(faults, "m") {
			pids := make([]partition.PartitionID, 0, len(cur.Partitions))
			for pid := range cur.Partitions {
				pids = append(pids, pid)
			}
			slices.Sort(pids)
			pid := pids[r.IntN(len(pids))]
			row, _ := cur.Partition(pid)
			dst := cur.QueueShardIDs[0]
			if dst == row.OwnerGroupID {
				dst = cur.QueueShardIDs[1]
			}
			if row.Migration == nil {
				if err := c.ctrl.StartPartitionMove(ctx, pid, dst); err == nil {
					moves++
					flog = append(flog, fmt.Sprintf("move p%d->g%d", pid, dst))
				}
			}
			time.Sleep(time.Duration(r.IntN(200)) * time.Millisecond)
		}
		kind := r.IntN(4)
		d := time.Duration(200+r.IntN(1800)) * time.Millisecond
		switch {
		case kind <= 1 && strings.Contains(faults, "k"):
			flog = append(flog, "crash "+victim)
			t.Log(time.Now().Format("05.000"), " crash ", victim)
			c.crashNode(victim)
			time.Sleep(d)
			c.reopenNode(victim)
		case kind == 2 && strings.Contains(faults, "i"):
			flog = append(flog, "isolate "+victim)
			c.net.set(victim, true)
			time.Sleep(d)
			c.net.set(victim, false)
		case kind == 3 && strings.Contains(faults, "i"):
			o := c.nodeOrder[r.IntN(3)]
			if o != victim {
				k := victim + ">" + o
				flog = append(flog, "cut "+k)
				c.net.set(k, true)
				time.Sleep(d)
				c.net.set(k, false)
			}
		}
		// Let each group return to three in-sync replicas before the next fault.
		dl := time.Now().Add(8 * time.Second)
		for time.Now().Before(dl) {
			ok := true
			for _, s := range tbl.QueueShardIDs {
				row, _ := c.coord.Table().Shard(s)
				if row.Primary == "" || len(row.InSync) < 3 || row.MinCommittedTerm < row.Term {
					ok = false
				}
			}
			if ok {
				break
			}
			time.Sleep(30 * time.Millisecond)
		}
	}
	close(stop)
	wg.Wait()
	t.Logf("faults=%d moves=%d: %s", len(flog), moves, strings.Join(flog, ", "))
	c.dump(t, "load-stopped")
	mdl := time.Now().Add(30 * time.Second)
	queueTCPWaitUntil(t, 40*time.Second, "moves finish", func() bool {
		if time.Now().After(mdl) {
			mdl = time.Now().Add(time.Hour)
			c.dump(t, "MOVE-STUCK")
		}
		for _, row := range c.coord.Table().Partitions {
			if row.Migration != nil || !row.OwnerActivated {
				return false
			}
		}
		return true
	})

	// Drain all remaining work.
	empty := 0
	dend := time.Now().Add(90 * time.Second)
	for empty < 5 && time.Now().Before(dend) {
		var gotN atomic.Int64
		var dwg sync.WaitGroup
		for i, p := range ptrs {
			dwg.Add(1)
			go func() {
				defer dwg.Done()
				dr := rand.New(rand.NewPCG(seed, uint64(9000+i)))
				sent := time.Now()
				cctx, cc := context.WithTimeout(ctx, 5*time.Second)
				resp, err := c.client.QueueClaimBatch(cctx, stqueue.ClaimBatchReq{
					Pointer:     p,
					MaxItems:    12,
					LeaseTTLMS:  5000,
					Provisional: true,
					ClientID:    "w",
				})
				cc()
				if err != nil {
					gotN.Add(1)
					t.Logf("drain claim err %v", err)
					return
				}
				gotN.Add(int64(len(resp.Items)))
				process(dr, resp.Items, sent, true)
			}()
		}
		dwg.Wait()
		got := int(gotN.Load())
		if got > 0 && time.Now().After(dend.Add(-10*time.Second)) {
			c.dump(t, "drain")
		}
		if got == 0 {
			empty++
			time.Sleep(1300 * time.Millisecond)
		} else {
			empty = 0
		}
	}
	lost, stuckProbe := 0, 0
	for _, it := range m.list {
		it.mu.Lock()
		if it.enq == qv2ChaosYes && it.ackAt.IsZero() && !it.ackMaybe && !it.cancelTry {
			lost++
			gi, gerr := c.client.QueueGetItem(ctx, stqueue.GetItemReq{ItemIDHash: it.key, Pointer: &it.ptr})
			if lost <= 5 {
				m.violate(it, "LOST deliv=%d getItem=(loc=%v inprog=%v at=%d err=%v)", it.deliv, gi.Location, gi.InProgress, gi.AtMS-c.clk.NowMS(), gerr)
			}
			if gerr == nil {
				stuckProbe++
			}
		}
		it.mu.Unlock()
	}
	t.Logf("drain rounds empty=%d timedout=%v", empty, time.Now().After(dend))
	left := map[string]int{}
	defer func() { t.Logf("LEFT classes %v", left) }()
	time.Sleep(3 * time.Second)

	// Replicas must converge in sync and return to empty across hot and cold tiers.
	sdl := time.Now().Add(18 * time.Second)
	queueTCPWaitUntil(t, 60*time.Second, "all in sync", func() bool {
		if time.Now().After(sdl) {
			sdl = time.Now().Add(15 * time.Second)
			c.dump(t, "NOT-IN-SYNC")
		}
		for _, s := range tbl.QueueShardIDs {
			row, _ := c.coord.Table().Shard(s)
			if row.Primary == "" || len(row.InSync) < 3 {
				return false
			}
			want := c.nodes[row.Primary].QueueGroup(s).rt.CommittedLSN()
			for _, id := range c.nodeOrder {
				if c.nodes[id].QueueGroup(s).rt.AppliedLSN() < want {
					return false
				}
			}
		}
		return true
	})
	for _, s := range tbl.QueueShardIDs {
		row, _ := c.coord.Table().Shard(s)
		for _, id := range c.nodeOrder {
			g := c.nodes[id].QueueGroup(s)
			for _, p := range g.sortedPartitionsSnapshot() {
				if pr, _ := c.coord.Table().Partition(p.partID); pr.OwnerGroupID != s {
					continue
				}
				st := p.qv2.Stats()
				live := 0
				for _, ptr := range ptrs {
					its, _ := p.qv2.PeekPointer(ctx, stqueue.PeekPointerReq{Pointer: ptr, MaxItems: 100})
					live += len(its)
					for _, x := range its {
						it := m.get(string(x.ItemID))
						if it == nil {
							t.Logf("LEFT unknown %s", x.ItemID)
							continue
						}
						cls := fmt.Sprintf("enq=%d acked=%v ackMaybe=%v cancelTry=%v cancelOK=%v deliv=%d", it.enq, !it.ackAt.IsZero(), it.ackMaybe, it.cancelTry, !it.cancelAt.IsZero(), it.deliv)
						left[cls]++
						if left[cls] <= 2 {
							t.Logf("LEFT %s at=%d inprog=%v %s hist=[%s]", it.id, x.AtMS-c.clk.NowMS(), x.InProgress, cls, strings.Join(it.hist, "; "))
						}
					}
				}
				t.Logf("g%d %s primary=%v p%d applied=%d live(peek)=%d hot=%d cold=%d inprog=%d missing=%d applyErrs=%d", s, id, row.Primary == id, p.partID, st.AppliedSeq, live, st.HotItems, st.ColdItems, st.InProgItems, st.ColdSegmentMissing, g.ApplyErrors())
				if (st.ColdItems > 0 || st.InProgItems > 0 || lost > 0) && p.pebbleHandle != nil {
					snap, serr := p.pebbleHandle.NewSnapshot()
					if serr == nil {
						iter, _ := snap.NewIter(nil, nil)
						rows := 0
						fam := map[string]int{}
						for ok := iter.First(); ok; ok = iter.Next() {
							lk := iter.LogicalKey()
							fam[fmt.Sprintf("%x", lk[:min(2, len(lk))])]++
							if len(lk) > 0 && lk[0] == coldstore.FamilyExactItem {
								rows++
								ik, sq, _ := coldstore.DecodeExactItemKey(lk)
								v, _ := iter.ValueAndErr()
								ev, _ := coldstore.DecodeExactItemVal(v)
								qid := ev.QueueID
								for _, it := range m.list {
									if it.key == stqueue.ItemKey(ik) {
										t.Logf("COLDROW g%d %s p%d qid=%d seq=%d seg=%d flags=%x item=%s hist=[%s]", s, id, p.partID, qid, sq, ev.Ref.SegmentID, ev.Flags, it.id, strings.Join(it.hist, "; "))
									}
								}
							}
						}
						_ = iter.Close()
						_ = snap.Close()
						t.Logf("COLDDUMP g%d %s p%d exactRows=%d families=%v", s, id, p.partID, rows, fam)
					}
				}
				if st.ColdItems > 0 && live == 0 && st.HotItems == 0 && st.InProgItems == 0 {
					before := st.ColdItems
					for range 2 {
						if _, cerr := g.Checkpoint(ctx); cerr != nil {
							t.Logf("checkpoint err %v", cerr)
						}
					}
					st = p.qv2.Stats()
					back := 0
					if row.Primary == id {
						for _, ptr := range ptrs {
							if tblNow := c.coord.Table(); tblNow != nil {
								r, _ := c.client.QueueClaimBatch(ctx, stqueue.ClaimBatchReq{Pointer: ptr, MaxItems: 16, LeaseTTLMS: 1000, Provisional: true, ClientID: "ghost"})
								back += len(r.Items)
							}
						}
					}
					t.Logf("CKPTFIX g%d %s p%d cold before=%d after=%d ghostDeliveries=%d", s, id, p.partID, before, st.ColdItems, back)
					if back > 0 {
						m.viol = append(m.viol, "GHOST AFTER CHECKPOINT")
					}
				}
				t.Logf("FOLLOWERIO g%d %s primary=%v coldReads=%d exactProbes=%d", s, id, row.Primary == id, st.FollowerColdPayloadReads, st.FollowerExactIndexProbes)
				if live > 0 || st.HotItems > 0 || st.ColdItems > 0 || st.InProgItems > 0 || st.ColdSegmentMissing > 0 {
					m.viol = append(m.viol, fmt.Sprintf("NOT EMPTY g%d %s p%d live=%d hot=%d cold=%d inprog=%d missing=%d", s, id, p.partID, live, st.HotItems, st.ColdItems, st.InProgItems, st.ColdSegmentMissing))
				}
			}
		}
	}
	pct := func(d []time.Duration, q float64) time.Duration {
		if len(d) == 0 {
			return 0
		}
		slices.Sort(d)
		return d[int(float64(len(d)-1)*q)]
	}
	t.Logf("seed=%d enq=%d enqUnk=%d deliv=%d ack=%d ackUnk=%d ackInvalid=%d commit=%d commitUnk=%d req=%d reqUnk=%d cancel=%d abandon=%d confirmInvalid=%d extInvalid=%d claimErr=%d", seed, m.c.enq.Load(), m.c.enqUnk.Load(), m.c.deliv.Load(), m.c.ack.Load(), m.c.ackUnk.Load(), m.c.ackInvalid.Load(), m.c.commit.Load(), m.c.commitUnk.Load(), m.c.req.Load(), m.c.reqUnk.Load(), m.c.cancel.Load(), m.c.abandon.Load(), m.c.confirmInvalid.Load(), m.c.extInvalid.Load(), m.c.claimErr.Load())
	t.Logf("latency enq p50=%v p99=%v ack p50=%v p99=%v", pct(m.lat.enq, .5), pct(m.lat.enq, .99), pct(m.lat.ack, .5), pct(m.lat.ack, .99))
	t.Logf("lost=%d still-present=%d violations=%d", lost, stuckProbe, len(m.viol))
	for i, v := range m.viol {
		if i < 12 {
			t.Log("VIOLATION ", v)
		}
	}
	require.Empty(t, m.viol)
}

// TestQueueV2MoveCrashChaos exercises a 3-node RF3 QueueV2 cluster under
// concurrent enqueue, claim, confirm, extend, requeue, commit-lease, cancel,
// and lease-abandonment traffic while injecting node crashes, network
// isolations/cuts, and live partition moves, then drains to empty and checks
// end-to-end safety and post-drain replica convergence.
func TestQueueV2MoveCrashChaos(t *testing.T) {
	env := func(k, d string) string {
		if v := os.Getenv(k); v != "" {
			return v
		}
		return d
	}
	defaultSecs := "12"
	if testing.Short() {
		defaultSecs = "4"
	}
	secs, _ := strconv.Atoi(env("QV2_CHAOS_SECS", defaultSecs))
	seed, _ := strconv.Atoi(env("QV2_CHAOS_SEED", "1"))
	n, _ := strconv.Atoi(env("QV2_CHAOS_N", "1"))
	for i := range n {
		s := uint64(seed + i)
		t.Run(fmt.Sprintf("seed%d", s), func(t *testing.T) {
			runQV2MoveCrashChaos(t, s, time.Duration(secs)*time.Second, env("QV2_CHAOS_LEGACY", "") != "", env("QV2_CHAOS_FAULTS", "kim"))
		})
	}
}
