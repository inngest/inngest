package cluster

import (
	"context"
	"errors"
	"fmt"
	randv2 "math/rand/v2"
	"net"
	"sync"
	"sync/atomic"
	"syscall"
	"testing"
	"time"

	stqueue "github.com/inngest/inngest/pkg/experimental/statestore/queue"
	"github.com/inngest/inngest/pkg/experimental/statestore/record/engine"
	"github.com/stretchr/testify/require"
)

// ============================================================================
// InspectRun fails closed
// ============================================================================

func TestQueueRunNotTrackedWireCodec(t *testing.T) {
	we := EncodeWireError(fmt.Errorf("shard 3: %w", stqueue.ErrRunNotTracked))
	require.Equal(t, WireErrQueueRunNotTracked, we.Code)
	got := DecodeWireError(we)
	require.ErrorIs(t, got, stqueue.ErrRunNotTracked)
	require.NotErrorIs(t, got, stqueue.ErrNotFound)

	b, err := EncodeQueueInspectRunResp(QueueInspectRunResp{Err: we})
	require.NoError(t, err)
	resp, err := DecodeQueueInspectRunResp(b)
	require.NoError(t, err)
	require.ErrorIs(t, DecodeWireError(resp.Err), stqueue.ErrRunNotTracked)
	require.False(t, resp.Resp.Tracked)
}

// inspectRunFaultTransport changes InspectRun replies on the client side.  it
// can fail one shard with a generic error, or answer Tracked false with no
// error as a server without ErrRunNotTracked does.
type inspectRunFaultTransport struct {
	inner          RPCTransport
	failShardPlus1 atomic.Uint32
	untrackedReply atomic.Bool
}

func (t *inspectRunFaultTransport) intercept(msgID uint8, payload []byte) ([]byte, bool, error) {
	if msgID != MsgQueueInspectRun {
		return nil, false, nil
	}
	req, err := DecodeQueueInspectRunReq(payload)
	if err != nil {
		return nil, false, nil
	}
	if sid := t.failShardPlus1.Load(); sid != 0 && req.Header.ShardID == sid-1 {
		b, encErr := EncodeQueueInspectRunResp(QueueInspectRunResp{
			Err: WireError{
				Code: WireErrGeneric,
				Msg:  "injected inspect failure",
			},
		})
		return b, true, encErr
	}
	return nil, false, nil
}

func (t *inspectRunFaultTransport) rewrite(msgID uint8, respID uint8, resp []byte, err error) (uint8, []byte, error) {
	if err != nil || msgID != MsgQueueInspectRun || !t.untrackedReply.Load() {
		return respID, resp, err
	}
	b, encErr := EncodeQueueInspectRunResp(QueueInspectRunResp{})
	return respID, b, encErr
}

func (t *inspectRunFaultTransport) Call(ctx context.Context, addr string, msgID uint8, payload []byte) (uint8, []byte, error) {
	if b, ok, err := t.intercept(msgID, payload); ok {
		return msgID, b, err
	}
	respID, resp, err := t.inner.Call(ctx, addr, msgID, payload)
	return t.rewrite(msgID, respID, resp, err)
}

func (t *inspectRunFaultTransport) CallBulk(ctx context.Context, addr string, msgID uint8, payload []byte) (uint8, []byte, error) {
	if b, ok, err := t.intercept(msgID, payload); ok {
		return msgID, b, err
	}
	respID, resp, err := t.inner.CallBulk(ctx, addr, msgID, payload)
	return t.rewrite(msgID, respID, resp, err)
}

// directQueueInspectRun sends MsgQueueInspectRun straight to n's RPC handler,
// with no client routing or retry.
func directQueueInspectRun(ctx context.Context, n *Node, tbl *Table, shardID uint32, scopeL4, groupID [16]byte) (QueueInspectRunResp, error) {
	sr, ok := tbl.Shard(shardID)
	if !ok {
		return QueueInspectRunResp{}, ErrShardNotFound
	}
	payload, err := EncodeQueueInspectRunReq(QueueInspectRunReq{
		Header: ClientHeader{
			ShardID:      shardID,
			Epoch:        sr.Epoch,
			TableVersion: tbl.Version,
		},
		ScopeL4: scopeL4,
		GroupID: groupID,
	})
	if err != nil {
		return QueueInspectRunResp{}, err
	}
	_, b, err := n.HandleRPC(ctx, MsgQueueInspectRun, payload)
	if err != nil {
		return QueueInspectRunResp{}, err
	}
	return DecodeQueueInspectRunResp(b)
}

func TestQueueInspectRunFailsClosedOverRPC(t *testing.T) {
	fc := newFinalizeProdCluster(t, finalizeProdClusterOpts{})
	ctx := fc.ctx
	ftr := &inspectRunFaultTransport{inner: fc.clientTr}
	c := fc.newClient(ftr)

	tbl := fc.coord.Table()
	l4A := findQueueGroupForShard(t, tbl, fc.sid0, 7101)
	l4B := findQueueGroupForShard(t, tbl, fc.sid0, 7202)
	l4C := findQueueGroupForShard(t, tbl, fc.sid1, 7303)
	require.NotEqual(t, l4A, l4B)
	ptr := makeFinalizeScopePointer(testBytes16(0x71), testBytes16(0x72), testBytes16(0x73), l4A, 31, 131)
	gid := makeFinalizeULIDGroup(fc.clk.NowMS(), 7001)
	unknown := makeFinalizeULIDGroup(fc.clk.NowMS(), 7002)
	ownerID := testBytes16(0x7F)

	// a run no shard tracks.  the zero scope fans out to every shard.
	for _, l4 := range [][16]byte{l4A, l4C, {}} {
		ins, err := c.QueueInspectRun(ctx, l4, unknown)
		require.ErrorIs(t, err, stqueue.ErrRunNotTracked, "l4=%x", l4)
		require.Equal(t, stqueue.InspectRunResp{}, ins)
	}

	enq, err := c.QueueEnqueue(ctx, stqueue.EnqueueReq{
		Pointer:         ptr,
		ItemID:          []byte("h1-start"),
		GroupID:         gid,
		AtMS:            fc.clk.NowMS() - 10,
		Payload:         []byte("s"),
		FinalizeOnEmpty: true,
	})
	require.NoError(t, err)
	_, err = c.QueueInspectRun(ctx, l4A, gid)
	require.ErrorIs(t, err, stqueue.ErrRunNotTracked, "a queued Start is not tracked")

	var claimed stqueue.ClaimedItem
	queueTCPWaitUntil(t, 5*time.Second, "claim h1 Start", func() bool {
		cb, cErr := c.QueueClaimBatch(ctx, stqueue.ClaimBatchReq{
			Pointer:     ptr,
			MaxItems:    1,
			LeaseTTLMS:  10_000,
			Provisional: true,
			OwnerID:     ownerID,
			ClientID:    "h1",
		})
		if cErr != nil || len(cb.Items) != 1 {
			return false
		}
		claimed = cb.Items[0]
		return true
	})
	require.Equal(t, enq.ItemIDHash, claimed.ItemIDHash)
	_, err = c.QueueConfirmLease(ctx, stqueue.ConfirmLeaseReq{
		ItemIDHash: claimed.ItemIDHash,
		LeaseToken: claimed.LeaseToken,
		LeaseTTLMS: 20_000,
		ClientID:   "h1",
	})
	require.NoError(t, err)

	// a tracked run answers by its own L4 and by fan-out.
	ins, err := c.QueueInspectRun(ctx, l4A, gid)
	require.NoError(t, err)
	require.True(t, ins.Tracked)
	require.Equal(t, uint32(1), ins.NormalJobs)
	require.False(t, ins.Finalizing)
	insFan, err := c.QueueInspectRun(ctx, [16]byte{}, gid)
	require.NoError(t, err)
	require.Equal(t, ins, insFan)

	// another L4 on the same shard, and an L4 on the other shard.
	for _, l4 := range [][16]byte{l4B, l4C} {
		got, iErr := c.QueueInspectRun(ctx, l4, gid)
		require.ErrorIs(t, iErr, stqueue.ErrRunNotTracked, "l4=%x", l4)
		require.Equal(t, stqueue.InspectRunResp{}, got)
	}

	// only the primary answers.  a follower replies with an error and no state.
	tbl = fc.coord.Table()
	sr, ok := tbl.Shard(fc.sid0)
	require.True(t, ok)
	sawFollower := false
	for _, nid := range sr.InSync {
		n := fc.liveNode(nid)
		require.NotNil(t, n)
		resp, dErr := directQueueInspectRun(ctx, n, tbl, fc.sid0, l4A, gid)
		require.NoError(t, dErr)
		if nid == sr.Primary {
			require.NoError(t, DecodeWireError(resp.Err))
			require.Equal(t, ins, resp.Resp)
			continue
		}
		sawFollower = true
		require.Error(t, DecodeWireError(resp.Err), "follower %s must not answer InspectRun", nid)
		require.Equal(t, stqueue.InspectRunResp{}, resp.Resp)
	}
	require.True(t, sawFollower)

	// a shard that cannot answer is never read as "not tracked".
	ftr.failShardPlus1.Store(fc.sid1 + 1)
	_, err = c.QueueInspectRun(ctx, [16]byte{}, unknown)
	require.Error(t, err)
	require.NotErrorIs(t, err, stqueue.ErrRunNotTracked)
	require.ErrorContains(t, err, "injected inspect failure")
	got, err := c.QueueInspectRun(ctx, [16]byte{}, gid)
	require.NoError(t, err, "the shard that tracks the run answers")
	require.Equal(t, ins, got)
	_, err = c.QueueInspectRun(ctx, l4C, gid)
	require.Error(t, err)
	require.NotErrorIs(t, err, stqueue.ErrRunNotTracked)
	ftr.failShardPlus1.Store(0)

	// a reply with Tracked false and no error reads as not tracked.
	ftr.untrackedReply.Store(true)
	_, err = c.QueueInspectRun(ctx, l4A, gid)
	require.ErrorIs(t, err, stqueue.ErrRunNotTracked)
	_, err = c.QueueInspectRun(ctx, [16]byte{}, gid)
	require.ErrorIs(t, err, stqueue.ErrRunNotTracked)
	ftr.untrackedReply.Store(false)
}

// ============================================================================
// Post-send transport faults and server-side F ack counting
// ============================================================================

// finalizePostSendResetTransport delivers every Nth Enqueue, ConfirmLease,
// AckLease and CommitLease request, then drops the reply and returns a
// connection reset.  the server has already run the op, so the client cannot
// know the outcome.
type finalizePostSendResetTransport struct {
	inner    RPCTransport
	every    int
	inFlight atomic.Int64

	mu     sync.Mutex
	hits   map[uint8]int
	resets map[uint8]int
}

func newFinalizePostSendResetTransport(inner RPCTransport, every int) *finalizePostSendResetTransport {
	return &finalizePostSendResetTransport{
		inner:  inner,
		every:  every,
		hits:   make(map[uint8]int),
		resets: make(map[uint8]int),
	}
}

func (t *finalizePostSendResetTransport) faulted(msgID uint8) bool {
	switch msgID {
	case MsgQueueEnqueue, MsgQueueConfirmLease, MsgQueueAckLease, MsgQueueCommitLease:
	default:
		return false
	}
	t.mu.Lock()
	defer t.mu.Unlock()
	t.hits[msgID]++
	if t.every > 0 && t.hits[msgID]%t.every == 0 {
		t.resets[msgID]++
		return true
	}
	return false
}

func postSendResetErr() error {
	return &net.OpError{
		Op:  "read",
		Net: "tcp",
		Err: syscall.ECONNRESET,
	}
}

func (t *finalizePostSendResetTransport) Call(ctx context.Context, addr string, msgID uint8, payload []byte) (uint8, []byte, error) {
	t.inFlight.Add(1)
	respID, resp, err := t.inner.Call(ctx, addr, msgID, payload)
	t.inFlight.Add(-1)
	if err == nil && t.faulted(msgID) {
		return 0, nil, postSendResetErr()
	}
	return respID, resp, err
}

func (t *finalizePostSendResetTransport) CallBulk(ctx context.Context, addr string, msgID uint8, payload []byte) (uint8, []byte, error) {
	t.inFlight.Add(1)
	respID, resp, err := t.inner.CallBulk(ctx, addr, msgID, payload)
	t.inFlight.Add(-1)
	if err == nil && t.faulted(msgID) {
		return 0, nil, postSendResetErr()
	}
	return respID, resp, err
}

func (t *finalizePostSendResetTransport) Resets() map[uint8]int {
	t.mu.Lock()
	defer t.mu.Unlock()
	out := make(map[uint8]int, len(t.resets))
	for k, v := range t.resets {
		out[k] = v
	}
	return out
}

// finalizeAckCounter counts F acks from the AckLease replies of the node RPC
// handler.  only the primary stages an ack, so a success reply means the
// primary committed and applied it.  a server-side outcome-unknown reply is
// counted apart.
type finalizeAckCounter struct {
	mu      sync.Mutex
	byKey   map[stqueue.ItemKey][16]byte
	ok      map[[16]byte]int
	unknown map[[16]byte]int
	byNode  map[string]int
}

func newFinalizeAckCounter() *finalizeAckCounter {
	return &finalizeAckCounter{
		byKey:   make(map[stqueue.ItemKey][16]byte),
		ok:      make(map[[16]byte]int),
		unknown: make(map[[16]byte]int),
		byNode:  make(map[string]int),
	}
}

func (a *finalizeAckCounter) track(gid [16]byte) {
	a.mu.Lock()
	a.byKey[stqueue.FinalizeItemKey(gid)] = gid
	a.mu.Unlock()
}

func (a *finalizeAckCounter) counts(gid [16]byte) (ok, unknown int) {
	a.mu.Lock()
	defer a.mu.Unlock()
	return a.ok[gid], a.unknown[gid]
}

func (a *finalizeAckCounter) wrap(id string, h Handler) Handler {
	return func(ctx context.Context, msgID uint8, payload []byte) (uint8, []byte, error) {
		var (
			key   stqueue.ItemKey
			isAck bool
		)
		if msgID == MsgQueueAckLease {
			if req, err := DecodeQueueAckLeaseReq(payload); err == nil {
				key = req.Req.ItemIDHash
				isAck = true
			}
		}
		respID, resp, err := h(ctx, msgID, payload)
		if !isAck || err != nil {
			return respID, resp, err
		}
		a.mu.Lock()
		gid, ok := a.byKey[key]
		a.mu.Unlock()
		if !ok {
			return respID, resp, err
		}
		parsed, pErr := DecodeQueueAckLeaseResp(resp)
		if pErr != nil {
			return respID, resp, err
		}
		a.mu.Lock()
		switch parsed.Err.Code {
		case WireErrNone:
			a.ok[gid]++
			a.byNode[id]++
		case WireErrMutationOutcomeUnknown:
			a.unknown[gid]++
		}
		a.mu.Unlock()
		return respID, resp, err
	}
}

// ============================================================================
// Failover oracle
// ============================================================================

// TestQueueFinalize3NodeFailoverFaultOracle runs FinalizeOnEmpty, singleton and
// plain runs on a 3-node TCP cluster with production mount options.  it kills
// the primary while client ops are in flight and while the follower has a
// deferred-apply backlog, and it injects connection resets after the send and
// outcome-unknown replies on Enqueue, ConfirmLease, AckLease and CommitLease.
// during and after the promotion, InspectRun must never answer a job count
// other than the true count.  at quiescence, every opted-in run has exactly
// one F acked at the primary, or two for the run that got a job while its F
// was live.  every in-sync replica has an empty tracker, no F items and no
// reserved finalize bytes.
func TestQueueFinalize3NodeFailoverFaultOracle(t *testing.T) {
	if testing.Short() {
		t.Skip("3-node failover oracle runs without -short")
	}
	const seed = uint64(2026120702)

	fc := newFinalizeProdCluster(t, finalizeProdClusterOpts{
		arenaMaxBytes:    8 << 10, // 32 Class-0 chunks so follower genuinely hits ErrArenaFull deferred-apply backlog
		maxKHot:          4,
		minKHot:          1,
		l0SlotMaxBytes:   1 << 10,
		queueLeaderIntv:  35 * time.Millisecond,
		queueMaintIntv:   120 * time.Millisecond,
		kvPersistIntv:    150 * time.Millisecond,
		kvPersistMinIntv: 100 * time.Millisecond,
		ctxTimeout:       150 * time.Second,
	})
	ctx := fc.ctx

	acks := newFinalizeAckCounter()
	fc.setHandlerWrap(acks.wrap)

	resetTr := newFinalizePostSendResetTransport(fc.clientTr, 5)
	dropTr := newFinalizeMultiOpDropTransport(resetTr, 7, 6, 6, 4)
	c := fc.newClient(dropTr)
	probeC := fc.newClient(fc.clientTr)

	tbl := fc.coord.Table()
	shardIDs := []uint32{fc.sid0, fc.sid1}

	type foScope struct {
		shardID uint32
		l4      [16]byte
		ptrStep stqueue.PointerKey
		ptrFin  stqueue.PointerKey
	}
	// scopes 0 to 3 carry the workload.  scope 4 is on the shard that fails
	// over and carries only the probe runs.
	scopes := make([]foScope, 5)
	for i := range scopes {
		sid := shardIDs[i%len(shardIDs)]
		if i == 4 {
			sid = fc.sid0
		}
		l4 := findQueueGroupForShard(t, tbl, sid, seed+uint64(500+i*31))
		ptr := makeFinalizeScopePointer(testBytes16(byte(0x10+i)), testBytes16(byte(0x20+i)), testBytes16(byte(0x30+i)), l4, uint64(40+i), uint64(140+i))
		scopes[i] = foScope{
			shardID: sid,
			l4:      l4,
			ptrStep: ptr,
			ptrFin:  stqueue.FinalizePointer(ptr.Scope),
		}
	}
	workScopes := scopes[:4]
	probeScope := scopes[4]

	type foKind uint8
	const (
		foFinalize foKind = iota
		foSingleton
		foPlain
	)
	type foRun struct {
		idx          int
		kind         foKind
		scope        int
		gid          [16]byte
		sglKey       [16]byte
		stepsTotal   int
		stepsSpawned int
		acked        map[string]bool
		done         bool
	}

	const totalRuns = 36
	baseTS := fc.clk.NowMS()
	rng := randv2.New(randv2.NewPCG(seed, seed^0x51ed270b))
	runs := make([]*foRun, totalRuns)
	runsByGID := make(map[[16]byte]*foRun, totalRuns)
	for i := range totalRuns {
		kind := foFinalize
		switch i % 6 {
		case 4:
			kind = foSingleton
		case 5:
			kind = foPlain
		}
		r := &foRun{
			idx:        i,
			kind:       kind,
			scope:      i % len(workScopes),
			gid:        makeFinalizeULIDGroup(baseTS+int64(i), uint32(100+i)),
			stepsTotal: 1 + rng.IntN(3),
			acked:      make(map[string]bool),
		}
		if kind == foSingleton {
			r.sglKey = stqueue.HashSingletonKey(fmt.Sprintf("fo-sgl-%d", i))
		}
		runs[i] = r
		runsByGID[r.gid] = r
		acks.track(r.gid)
	}
	startID := func(r *foRun) string { return fmt.Sprintf("fo-r%02d-start", r.idx) }
	stepID := func(r *foRun, n int) string { return fmt.Sprintf("fo-r%02d-step-%d", r.idx, n) }

	isUnknown := func(err error) bool {
		return errors.Is(err, stqueue.ErrMutationOutcomeUnknown) || errors.Is(err, engine.ErrMutationOutcomeUnknown)
	}
	isFull := func(err error) bool {
		return errors.Is(err, stqueue.ErrArenaFull) || errors.Is(err, stqueue.ErrOverlayFull)
	}
	isDup := func(err error) bool {
		return errors.Is(err, stqueue.ErrDuplicateItem) || errors.Is(err, stqueue.ErrIdempotentDuplicate)
	}
	isLeaseGone := func(err error) bool {
		return errors.Is(err, stqueue.ErrInvalidLease) || errors.Is(err, stqueue.ErrNotFound) || errors.Is(err, stqueue.ErrCanceled)
	}
	isDefinitive := func(err error) bool {
		return isDup(err) || isLeaseGone(err) ||
			errors.Is(err, stqueue.ErrInvalidArg) ||
			errors.Is(err, stqueue.ErrSingletonExists) ||
			errors.Is(err, stqueue.ErrItemLeased) ||
			errors.Is(err, stqueue.ErrRunNotTracked)
	}
	const opBudget = 20 * time.Second

	// itemGone reads the item through the probe client until it gets a
	// definite answer.
	itemGone := func(key stqueue.ItemKey, ptr stqueue.PointerKey) (bool, error) {
		deadline := time.Now().Add(opBudget)
		for {
			p := ptr
			_, err := probeC.QueueGetItem(ctx, stqueue.GetItemReq{
				ItemIDHash: key,
				Pointer:    &p,
			})
			if err == nil {
				return false, nil
			}
			if errors.Is(err, stqueue.ErrNotFound) {
				return true, nil
			}
			if time.Now().After(deadline) {
				return false, fmt.Errorf("get item %x: %w", key, err)
			}
			time.Sleep(15 * time.Millisecond)
		}
	}

	// relieveArena spills cold jobs on every replica of sid and checkpoints
	// the primary.  it does not force a follower persist pass, so the follower
	// keeps its deferred-apply backlog.
	relieveArena := func(sid uint32) {
		sr, ok := fc.coord.Table().Shard(sid)
		if !ok {
			return
		}
		for _, nid := range fc.nodeIDs {
			n := fc.liveNode(nid)
			if n == nil {
				continue
			}
			qs := n.QueueShard(sid)
			if qs == nil || qs.NeedsCatchup() {
				continue
			}
			if nid == sr.Primary {
				_ = qs.ReclaimWALContext(ctx)
			}
			_, _ = qs.MaintainCold(ctx, qs.EffectiveNowMS(fc.clk.NowMS()))
		}
	}

	enqueueT := func(cl *Client, sid uint32, req stqueue.EnqueueReq) error {
		deadline := time.Now().Add(opBudget)
		for {
			_, err := cl.QueueEnqueue(ctx, req)
			switch {
			case err == nil, isDup(err):
				// item IDs are unique per run and step, so a duplicate means an
				// earlier attempt or an earlier run of the step committed it.
				return nil
			case isFull(err):
				relieveArena(sid)
			case isDefinitive(err):
				return fmt.Errorf("enqueue %s: %w", req.ItemID, err)
			}
			if time.Now().After(deadline) {
				return fmt.Errorf("enqueue %s: %w", req.ItemID, err)
			}
			time.Sleep(15 * time.Millisecond)
		}
	}

	// confirmT returns false when the lease is gone.  the item comes back
	// after the lease expires.
	confirmT := func(sid uint32, it stqueue.ClaimedItem, ttlMS int64) (bool, error) {
		deadline := time.Now().Add(opBudget)
		for {
			_, err := c.QueueConfirmLease(ctx, stqueue.ConfirmLeaseReq{
				ItemIDHash: it.ItemIDHash,
				LeaseToken: it.LeaseToken,
				LeaseTTLMS: ttlMS,
				ClientID:   "fo-worker",
			})
			switch {
			case err == nil:
				return true, nil
			case isLeaseGone(err):
				return false, nil
			case isFull(err):
				relieveArena(sid)
			case isDefinitive(err):
				return false, fmt.Errorf("confirm %s: %w", it.ItemID, err)
			}
			if time.Now().After(deadline) {
				return false, fmt.Errorf("confirm %s: %w", it.ItemID, err)
			}
			time.Sleep(15 * time.Millisecond)
		}
	}

	// ackT returns true when the item is gone after the ack.
	ackT := func(cl *Client, sid uint32, it stqueue.ClaimedItem) (bool, error) {
		deadline := time.Now().Add(opBudget)
		for {
			err := cl.QueueAckLease(ctx, stqueue.AckLeaseReq{
				ItemIDHash: it.ItemIDHash,
				LeaseToken: it.LeaseToken,
				ClientID:   "fo-worker",
			})
			switch {
			case err == nil:
				return true, nil
			case isLeaseGone(err):
				return itemGone(it.ItemIDHash, it.Pointer)
			case isFull(err):
				relieveArena(sid)
			case isDefinitive(err):
				return false, fmt.Errorf("ack %s: %w", it.ItemID, err)
			}
			if time.Now().After(deadline) {
				return false, fmt.Errorf("ack %s: %w", it.ItemID, err)
			}
			time.Sleep(15 * time.Millisecond)
		}
	}

	commitT := func(sid uint32, it stqueue.ClaimedItem, next []stqueue.EnqueueReq) (bool, error) {
		deadline := time.Now().Add(opBudget)
		for {
			_, err := c.QueueCommitLease(ctx, stqueue.CommitLeaseReq{
				Ack: stqueue.AckLeaseReq{
					ItemIDHash: it.ItemIDHash,
					LeaseToken: it.LeaseToken,
					ClientID:   "fo-worker",
				},
				Next: next,
			})
			switch {
			case err == nil:
				return true, nil
			case isUnknown(err):
				if gone, gErr := itemGone(it.ItemIDHash, it.Pointer); gErr != nil || gone {
					return gone, gErr
				}
			case isLeaseGone(err):
				return itemGone(it.ItemIDHash, it.Pointer)
			case isDup(err):
				// an earlier run of this step enqueued the successors.
				for _, n := range next {
					if eErr := enqueueT(c, sid, n); eErr != nil {
						return false, eErr
					}
				}
				return ackT(c, sid, it)
			case isFull(err):
				relieveArena(sid)
			case isDefinitive(err):
				return false, fmt.Errorf("commit %s: %w", it.ItemID, err)
			}
			if time.Now().After(deadline) {
				return false, fmt.Errorf("commit %s: %w", it.ItemID, err)
			}
			time.Sleep(15 * time.Millisecond)
		}
	}

	enqueueStarts := func(from, to int) {
		for _, r := range runs[from:to] {
			sc := workScopes[r.scope]
			req := stqueue.EnqueueReq{
				Pointer:         sc.ptrStep,
				ItemID:          []byte(startID(r)),
				GroupID:         r.gid,
				AtMS:            fc.clk.NowMS() - 20,
				Payload:         []byte("start"),
				FinalizeOnEmpty: r.kind != foPlain,
			}
			if r.kind == foSingleton {
				req.HasSingletonKey = true
				req.TrackSingleton = true
				req.SingletonKeyHash = r.sglKey
			}
			require.NoError(t, enqueueT(c, sc.shardID, req))
		}
	}

	// drain claims and runs the jobs of runs[from:to] until every run is done.
	// it runs on another goroutine during the failover, so it reports errors
	// and does not call require.
	var workerOps atomic.Int64
	drain := func(from, to int, wrng *randv2.Rand) error {
		runDone := func(r *foRun) (bool, error) {
			if r.done {
				return true, nil
			}
			if r.kind == foPlain {
				r.done = len(r.acked) == 1+r.stepsTotal
				return r.done, nil
			}
			okN, unkN := acks.counts(r.gid)
			if okN+unkN == 0 {
				return false, nil
			}
			cctx, cancel := context.WithTimeout(ctx, time.Second)
			_, err := probeC.QueueInspectRun(cctx, workScopes[r.scope].l4, r.gid)
			cancel()
			if errors.Is(err, stqueue.ErrRunNotTracked) {
				r.done = true
			}
			return r.done, nil
		}
		processStep := func(sc foScope, it stqueue.ClaimedItem) error {
			r, ok := runsByGID[it.GroupID]
			if !ok {
				return fmt.Errorf("claimed unknown group %x", it.GroupID)
			}
			leaseOK, err := confirmT(sc.shardID, it, 8_000)
			if err != nil || !leaseOK {
				return err
			}
			workerOps.Add(1)
			if r.stepsSpawned < r.stepsTotal {
				toSpawn := min(r.stepsTotal-r.stepsSpawned, 1+wrng.IntN(2))
				next := make([]stqueue.EnqueueReq, toSpawn)
				for k := range toSpawn {
					next[k] = stqueue.EnqueueReq{
						Pointer:        sc.ptrStep,
						ItemID:         []byte(stepID(r, r.stepsSpawned+k+1)),
						GroupID:        r.gid,
						AtMS:           fc.clk.NowMS() - 5,
						Payload:        []byte("step"),
						TrackSingleton: r.kind == foSingleton,
					}
				}
				var acked bool
				if wrng.IntN(3) != 0 {
					acked, err = commitT(sc.shardID, it, next)
				} else {
					for _, n := range next {
						if err = enqueueT(c, sc.shardID, n); err != nil {
							return err
						}
					}
					acked, err = ackT(c, sc.shardID, it)
				}
				if err != nil {
					return err
				}
				if acked {
					r.stepsSpawned += toSpawn
					r.acked[string(it.ItemID)] = true
				}
				return nil
			}
			acked, err := ackT(c, sc.shardID, it)
			if err != nil {
				return err
			}
			if acked {
				r.acked[string(it.ItemID)] = true
			}
			return nil
		}
		processF := func(sc foScope, it stqueue.ClaimedItem) error {
			r, ok := runsByGID[it.GroupID]
			if !ok {
				return fmt.Errorf("claimed F of unknown group %x", it.GroupID)
			}
			if r.kind == foPlain {
				return fmt.Errorf("plain run %d got an F", r.idx)
			}
			// a live F means the run is tracked with no normal jobs.  an error
			// is a valid answer during a failover, a wrong count is not.
			var scope [16]byte
			if r.idx%2 == 0 {
				scope = sc.l4
			}
			cctx, cancel := context.WithTimeout(ctx, time.Second)
			ins, err := probeC.QueueInspectRun(cctx, scope, r.gid)
			cancel()
			if errors.Is(err, stqueue.ErrRunNotTracked) {
				return fmt.Errorf("run %d: InspectRun says not tracked while its F is live", r.idx)
			}
			if err == nil && (!ins.Tracked || ins.NormalJobs != 0 || !ins.Finalizing || ins.HasSingleton) {
				return fmt.Errorf("run %d: InspectRun with live F answered %+v", r.idx, ins)
			}
			_, err = ackT(c, sc.shardID, it)
			workerOps.Add(1)
			return err
		}

		deadline := time.Now().Add(60 * time.Second)
		for {
			allDone := true
			for _, r := range runs[from:to] {
				d, err := runDone(r)
				if err != nil {
					return err
				}
				allDone = allDone && d
			}
			if allDone {
				return nil
			}
			if time.Now().After(deadline) {
				return fmt.Errorf("drain[%d:%d] timed out", from, to)
			}
			progressed := false
			for _, sc := range workScopes {
				cb, err := c.QueueClaimBatch(ctx, stqueue.ClaimBatchReq{
					Pointer:     sc.ptrStep,
					MaxItems:    2,
					LeaseTTLMS:  8_000,
					Provisional: true,
					OwnerID:     testBytes16(0xF2),
					ClientID:    "fo-worker",
				})
				if err == nil {
					for _, it := range cb.Items {
						progressed = true
						if pErr := processStep(sc, it); pErr != nil {
							return pErr
						}
					}
				}
				fb, err := c.QueueClaimBatch(ctx, stqueue.ClaimBatchReq{
					Pointer:     sc.ptrFin,
					MaxItems:    2,
					LeaseTTLMS:  8_000,
					Provisional: false,
					OwnerID:     testBytes16(0xF2),
					ClientID:    "fo-worker",
				})
				if err == nil {
					for _, it := range fb.Items {
						progressed = true
						if it.Flags&stqueue.ItemFlagFinalize == 0 {
							return fmt.Errorf("finalize pointer returned a job without the finalize flag: %s", it.ItemID)
						}
						if pErr := processF(sc, it); pErr != nil {
							return pErr
						}
					}
				}
			}
			if !progressed {
				time.Sleep(20 * time.Millisecond)
			}
		}
	}

	// parity waits for 2 in-sync replicas first.  a loaded host can drop a
	// replica from InSync for a while, and that is not what this checks.
	parity := func(label string) {
		for _, sid := range shardIDs {
			queueTCPWaitUntil(t, 30*time.Second, fmt.Sprintf("%s: shard %d has 2 applied in-sync replicas", label, sid), func() bool {
				sr, ok := fc.coord.Table().Shard(sid)
				if !ok || sr.Primary == "" || len(sr.InSync) < 2 {
					return false
				}
				pn := fc.liveNode(sr.Primary)
				if pn == nil || pn.QueueShard(sid) == nil {
					return false
				}
				target := pn.QueueShard(sid).CommittedLSN()
				for _, nid := range sr.InSync {
					n := fc.liveNode(nid)
					if n == nil {
						return false
					}
					_ = n.PersistKVCommitsNow()
					qs := n.QueueShard(sid)
					if qs == nil || qs.HasPendingApply() || qs.AppliedLSN() < target {
						return false
					}
				}
				return true
			})
			fc.assertReplicaRunTrackerParity(sid, 2, fmt.Sprintf("%s_shard_%d", label, sid))
		}
	}

	// --- phase 1: runs 0 to 11 with faults, no failover ---
	enqueueStarts(0, 12)
	require.NoError(t, drain(0, 12, randv2.New(randv2.NewPCG(seed, 1))))
	parity("after_wave_0")

	// --- phase 2: probe runs, in-flight load, primary kill during a backlog ---
	type probeRun struct {
		gid      [16]byte
		startTok uint64
		startKey stqueue.ItemKey
		extras   []stqueue.ItemKey
		wantJobs uint32
		wantFin  bool
	}
	probes := make([]*probeRun, 4)
	probeOwner := testBytes16(0xF3)
	for i := range probes {
		gid := makeFinalizeULIDGroup(baseTS+500+int64(i), uint32(500+i))
		acks.track(gid)
		require.NoError(t, enqueueT(probeC, fc.sid0, stqueue.EnqueueReq{
			Pointer:         probeScope.ptrStep,
			ItemID:          []byte(fmt.Sprintf("fo-probe-%d-start", i)),
			GroupID:         gid,
			AtMS:            fc.clk.NowMS() - 10,
			Payload:         []byte("probe"),
			FinalizeOnEmpty: true,
		}))
		var it stqueue.ClaimedItem
		queueTCPWaitUntil(t, 5*time.Second, "claim probe Start", func() bool {
			cb, err := probeC.QueueClaimBatch(ctx, stqueue.ClaimBatchReq{
				Pointer:     probeScope.ptrStep,
				MaxItems:    1,
				LeaseTTLMS:  60_000,
				Provisional: true,
				OwnerID:     probeOwner,
				ClientID:    "fo-probe",
			})
			if err != nil || len(cb.Items) != 1 {
				return false
			}
			it = cb.Items[0]
			return true
		})
		require.Equal(t, gid, it.GroupID)
		_, err := probeC.QueueConfirmLease(ctx, stqueue.ConfirmLeaseReq{
			ItemIDHash: it.ItemIDHash,
			LeaseToken: it.LeaseToken,
			LeaseTTLMS: 60_000,
			ClientID:   "fo-probe",
		})
		require.NoError(t, err)
		probes[i] = &probeRun{
			gid:      gid,
			startTok: it.LeaseToken,
			startKey: it.ItemIDHash,
			wantJobs: 1,
		}
	}
	// the last probe run acks its Start, so its F is live and it has no jobs.
	lastProbe := probes[len(probes)-1]
	require.NoError(t, probeC.QueueAckLease(ctx, stqueue.AckLeaseReq{
		ItemIDHash: lastProbe.startKey,
		LeaseToken: lastProbe.startTok,
		ClientID:   "fo-probe",
	}))
	lastProbe.wantJobs = 0
	lastProbe.wantFin = true
	ins, err := probeC.QueueInspectRun(ctx, probeScope.l4, lastProbe.gid)
	require.NoError(t, err)
	require.True(t, ins.Finalizing)
	require.Zero(t, ins.NormalJobs)

	enqueueStarts(12, 30)
	workerErr := make(chan error, 1)
	go func() {
		workerErr <- drain(12, 30, randv2.New(randv2.NewPCG(seed, 2)))
	}()
	queueTCPWaitUntil(t, 30*time.Second, "worker ops in flight before the kill", func() bool {
		return workerOps.Load() >= 6
	})

	survFQS := fc.nodes[fc.survivingFollower].QueueShard(fc.sid0)
	require.NotNil(t, survFQS)
	addProbeExtra := func(p *probeRun, n int) {
		id := fmt.Sprintf("fo-probe-%x-extra-%d", p.gid[12:], n)
		require.NoError(t, enqueueT(probeC, fc.sid0, stqueue.EnqueueReq{
			Pointer: probeScope.ptrStep,
			ItemID:  []byte(id),
			GroupID: p.gid,
			AtMS:    fc.clk.NowMS() + int64(10*time.Minute/time.Millisecond),
			Payload: []byte("extra"),
		}))
		p.extras = append(p.extras, stqueue.HashItemID([]byte(id)))
		p.wantJobs++
	}
	// the last probe run gets one job after its F, so a stale answer from a
	// replica that has not applied it says 0 jobs.  a job enqueued while F is
	// live makes the ack of that F enqueue a second F for the run.
	addProbeExtra(lastProbe, 0)
	backlogAtKill := false
	backlogDeadline := time.Now().Add(30 * time.Second)
	for attempt := 0; !backlogAtKill && time.Now().Before(backlogDeadline); attempt++ {
		for _, p := range probes[:len(probes)-1] {
			addProbeExtra(p, attempt)
		}
		// the follower applies committed records on its next persist pass.
		for range 200 {
			if backlogAtKill = survFQS.HasPendingApply(); backlogAtKill {
				break
			}
			time.Sleep(time.Millisecond)
		}
	}
	require.True(t, backlogAtKill, "the follower must have a deferred-apply backlog at the kill")
	select {
	case wErr := <-workerErr:
		t.Fatalf("the worker finished before the kill: %v", wErr)
	default:
	}
	inFlightAtKill := resetTr.inFlight.Load()
	opsBeforeKill := workerOps.Load()
	fc.stopNode(fc.origPrimary)
	t.Logf("killed %s: follower backlog=%v client ops in flight=%d worker ops before kill=%d",
		fc.origPrimary, backlogAtKill, inFlightAtKill, opsBeforeKill)

	// probe every replica and the routed client during and after the promotion.
	var (
		promoted        atomic.Bool
		stopProbe       atomic.Bool
		callsDuring     atomic.Int64
		okAfter         atomic.Int64
		directDuring    atomic.Int64
		directOK        atomic.Int64
		directErr       atomic.Int64
		clientErrDuring atomic.Int64
		violationMu     sync.Mutex
		violations      []string
	)
	check := func(src string, p *probeRun, got stqueue.InspectRunResp) {
		if got.Tracked && got.NormalJobs == p.wantJobs && got.Finalizing == p.wantFin {
			return
		}
		violationMu.Lock()
		violations = append(violations, fmt.Sprintf("%s run %x: got %+v want jobs=%d finalizing=%v",
			src, p.gid[12:], got, p.wantJobs, p.wantFin))
		violationMu.Unlock()
	}
	violation := func(msg string) {
		violationMu.Lock()
		violations = append(violations, msg)
		violationMu.Unlock()
	}
	var probeWG sync.WaitGroup
	// the routed client follows the routing table to the new primary.
	probeWG.Add(1)
	go func() {
		defer probeWG.Done()
		for i := 0; !stopProbe.Load(); i++ {
			for _, p := range probes {
				during := !promoted.Load()
				if during {
					callsDuring.Add(1)
				}
				var scope [16]byte
				if i%2 == 0 {
					scope = probeScope.l4
				}
				cctx, cancel := context.WithTimeout(ctx, time.Second)
				got, err := probeC.QueueInspectRun(cctx, scope, p.gid)
				cancel()
				switch {
				case err == nil:
					check("client", p, got)
					if !during {
						okAfter.Add(1)
					}
				case errors.Is(err, stqueue.ErrRunNotTracked):
					// every probe run is tracked for the whole window.
					violation(fmt.Sprintf("client run %x: not tracked", p.gid[12:]))
				case during:
					clientErrDuring.Add(1)
				}
			}
		}
	}()
	// direct calls reach every live replica with no routing, including the
	// follower in the middle of its promotion.
	probeWG.Add(1)
	go func() {
		defer probeWG.Done()
		for !stopProbe.Load() {
			ptbl := fc.coord.Table()
			for _, p := range probes {
				for _, nid := range fc.nodeIDs {
					n := fc.liveNode(nid)
					if n == nil {
						continue
					}
					if !promoted.Load() {
						directDuring.Add(1)
					}
					dctx, dcancel := context.WithTimeout(ctx, 300*time.Millisecond)
					resp, dErr := directQueueInspectRun(dctx, n, ptbl, fc.sid0, probeScope.l4, p.gid)
					dcancel()
					if dErr == nil && errors.Is(DecodeWireError(resp.Err), stqueue.ErrRunNotTracked) {
						violation(fmt.Sprintf("node %s run %x: not tracked", nid, p.gid[12:]))
						continue
					}
					if dErr != nil || DecodeWireError(resp.Err) != nil {
						directErr.Add(1)
						continue
					}
					directOK.Add(1)
					check("node "+nid, p, resp.Resp)
				}
			}
			// a short pause keeps this loop from starving the promotion.
			time.Sleep(100 * time.Microsecond)
		}
	}()

	failoverDeadline := time.Now().Add(30 * time.Second)
	for {
		sr, ok := fc.coord.Table().Shard(fc.sid0)
		rep := fc.nodes[fc.survivingFollower].Replica(fc.sid0)
		qs := fc.nodes[fc.survivingFollower].QueueShard(fc.sid0)
		if ok && sr.Primary == fc.survivingFollower && sr.MinCommittedTerm >= sr.Term &&
			rep != nil && rep.IsOpen() && rep.Mode() == ModePrimary && qs != nil && !qs.IsFenced() && !qs.ReadyHub().IsResyncing() {
			break
		}
		if time.Now().After(failoverDeadline) {
			stopProbe.Store(true)
			probeWG.Wait()
			var state string
			if qs != nil {
				state = fmt.Sprintf("fenced=%v catchup=%v pending=%v applied=%d committed=%d applyErr=%v unhealthy=%v",
					qs.IsFenced(), qs.NeedsCatchup(), qs.HasPendingApply(), qs.AppliedLSN(), qs.CommittedLSN(), qs.LastApplyError(), qs.UnhealthyError())
			}
			var mode ReplicaMode
			if rep != nil {
				mode = rep.Mode()
			}
			t.Fatalf("sid0 did not fail over to %s: row=%+v mode=%s shard=%s", fc.survivingFollower, sr, mode, state)
		}
		time.Sleep(10 * time.Millisecond)
	}
	promoted.Store(true)
	queueTCPWaitUntil(t, 20*time.Second, "routed InspectRun answers after promotion", func() bool {
		return okAfter.Load() >= int64(len(probes))
	})
	stopProbe.Store(true)
	probeWG.Wait()
	t.Logf("promotion probes: routed during=%d routed errors during=%d routed ok after=%d direct during=%d direct ok=%d direct errors=%d",
		callsDuring.Load(), clientErrDuring.Load(), okAfter.Load(), directDuring.Load(), directOK.Load(), directErr.Load())
	violationMu.Lock()
	require.Empty(t, violations, "InspectRun answered a wrong job count during or after the promotion")
	violationMu.Unlock()
	require.Positive(t, callsDuring.Load(), "routed InspectRun must run during the promotion")
	require.Positive(t, directDuring.Load(), "direct InspectRun must run during the promotion")

	require.NoError(t, <-workerErr)
	require.Greater(t, workerOps.Load(), opsBeforeKill, "the worker must finish ops after the kill")

	// finish the probe runs.  cancelling the extra jobs brings each run to 0,
	// which enqueues F, except the last run whose F is already live.
	for _, p := range probes {
		for _, key := range p.extras {
			require.NoError(t, probeC.QueueCancelItem(ctx, stqueue.CancelItemReq{
				Pointer:    probeScope.ptrStep,
				ItemIDHash: key,
				GroupID:    p.gid,
			}))
		}
		if p != lastProbe {
			require.NoError(t, probeC.QueueAckLease(ctx, stqueue.AckLeaseReq{
				ItemIDHash: p.startKey,
				LeaseToken: p.startTok,
				ClientID:   "fo-probe",
			}))
		}
		ins, err := probeC.QueueInspectRun(ctx, probeScope.l4, p.gid)
		require.NoError(t, err)
		require.True(t, ins.Finalizing)
		require.Zero(t, ins.NormalJobs)
	}
	queueTCPWaitUntil(t, 10*time.Second, "probe runs finalized", func() bool {
		fb, err := probeC.QueueClaimBatch(ctx, stqueue.ClaimBatchReq{
			Pointer:     probeScope.ptrFin,
			MaxItems:    len(probes),
			LeaseTTLMS:  8_000,
			Provisional: false,
			OwnerID:     probeOwner,
			ClientID:    "fo-probe",
		})
		if err == nil {
			for _, it := range fb.Items {
				gone, aErr := ackT(probeC, fc.sid0, it)
				require.NoError(t, aErr)
				require.True(t, gone)
			}
		}
		for _, p := range probes {
			if _, iErr := probeC.QueueInspectRun(ctx, probeScope.l4, p.gid); !errors.Is(iErr, stqueue.ErrRunNotTracked) {
				return false
			}
		}
		return true
	})

	// --- phase 3: the killed node rejoins with a wiped disk ---
	fc.wipeAndRestartNode(fc.origPrimary)
	queueTCPWaitUntil(t, 40*time.Second, "both queue shards back to 2 in-sync replicas", func() bool {
		for _, sid := range shardIDs {
			sr, ok := fc.coord.Table().Shard(sid)
			if !ok || len(sr.InSync) < 2 {
				return false
			}
			for _, nid := range sr.InSync {
				n := fc.liveNode(nid)
				if n == nil {
					return false
				}
				qs := n.QueueShard(sid)
				if qs == nil || qs.NeedsCatchup() || qs.HasPendingApply() {
					return false
				}
			}
		}
		return true
	})
	parity("after_failover")

	// --- phase 4: runs 30 to 35 on the new primaries ---
	enqueueStarts(30, totalRuns)
	require.NoError(t, drain(30, totalRuns, randv2.New(randv2.NewPCG(seed, 3))))
	parity("after_wave_2")

	// --- quiescence ---
	resets := resetTr.Resets()
	dEnq, dConf, dAck, dCommit := dropTr.Counts()
	t.Logf("post-send resets: enqueue=%d confirm=%d ack=%d commit=%d; dropped replies: enqueue=%d confirm=%d ack=%d commit=%d",
		resets[MsgQueueEnqueue], resets[MsgQueueConfirmLease], resets[MsgQueueAckLease], resets[MsgQueueCommitLease],
		dEnq, dConf, dAck, dCommit)
	for _, msgID := range []uint8{MsgQueueEnqueue, MsgQueueConfirmLease, MsgQueueAckLease, MsgQueueCommitLease} {
		require.Positive(t, resets[msgID], "expected post-send resets for msg %d", msgID)
	}
	require.Positive(t, dEnq)
	require.Positive(t, dConf)
	require.Positive(t, dAck)
	require.Positive(t, dCommit)

	allGIDs := make([][16]byte, 0, totalRuns+len(probes))
	optedIn := make(map[[16]byte]bool, totalRuns+len(probes))
	finPtr := make(map[[16]byte]stqueue.PointerKey, totalRuns+len(probes))
	l4Of := make(map[[16]byte][16]byte, totalRuns+len(probes))
	for _, r := range runs {
		allGIDs = append(allGIDs, r.gid)
		optedIn[r.gid] = r.kind != foPlain
		finPtr[r.gid] = workScopes[r.scope].ptrFin
		l4Of[r.gid] = workScopes[r.scope].l4
	}
	for _, p := range probes {
		allGIDs = append(allGIDs, p.gid)
		optedIn[p.gid] = true
		finPtr[p.gid] = probeScope.ptrFin
		l4Of[p.gid] = probeScope.l4
	}
	for _, gid := range allGIDs {
		okN, unkN := acks.counts(gid)
		if optedIn[gid] {
			wantF := 1
			if gid == lastProbe.gid {
				wantF = 2
			}
			require.LessOrEqual(t, okN, wantF, "run %x: too many F acked at the primary", gid[12:])
			require.True(t, okN == wantF || okN+unkN >= wantF, "run %x: want %d F acked at the primary (ok=%d unknown=%d)", gid[12:], wantF, okN, unkN)
		} else {
			require.Zero(t, okN+unkN, "plain run %x must never have an F acked", gid[12:])
		}
		_, err := probeC.QueueInspectRun(ctx, l4Of[gid], gid)
		require.ErrorIs(t, err, stqueue.ErrRunNotTracked, "run %x must be untracked", gid[12:])
		_, err = probeC.QueueInspectRun(ctx, [16]byte{}, gid)
		require.ErrorIs(t, err, stqueue.ErrRunNotTracked, "run %x must be untracked on every shard", gid[12:])
		gone, err := itemGone(stqueue.FinalizeItemKey(gid), finPtr[gid])
		require.NoError(t, err)
		require.True(t, gone, "run %x must have no F item", gid[12:])
	}

	for _, sid := range shardIDs {
		snap := fc.assertReplicaRunTrackerParity(sid, 2, fmt.Sprintf("quiescence_shard_%d", sid))
		require.Empty(t, snap, "shard %d must have no tracked runs", sid)
		sr, ok := fc.coord.Table().Shard(sid)
		require.True(t, ok)
		for _, nid := range sr.InSync {
			qs := fc.liveNode(nid).QueueShard(sid)
			require.Zero(t, qs.ReservedFinalizeBytes(), "shard %d node %s ReservedFinalizeBytes", sid, nid)
			// the surviving follower applied every record of sid0 on one Table,
			// and only the last probe run had a second F.  a restored Table
			// counts from its restore, so the rejoined node is not checked.
			switch {
			case sid == fc.sid0 && nid == fc.survivingFollower:
				require.Equal(t, uint64(1), qs.FinalizeRearmCount(), "shard %d node %s second F count", sid, nid)
			case sid != fc.sid0:
				require.Zero(t, qs.FinalizeRearmCount(), "shard %d node %s second F count", sid, nid)
			}
			require.NoError(t, qs.Table().VerifyRunTrackerInvariants(), "shard %d node %s", sid, nid)
			st := qs.Table().Stats()
			require.Zero(t, st.HotItemCount+st.L0ItemCount+st.InProgCount, "shard %d node %s has live items: %+v", sid, nid, st)
		}
	}
}
