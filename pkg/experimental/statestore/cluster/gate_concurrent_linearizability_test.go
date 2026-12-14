package cluster_test

import (
	"cmp"
	"context"
	"encoding/binary"
	"errors"
	"flag"
	"fmt"
	"math/rand/v2"
	"path/filepath"
	"slices"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/anishathalye/porcupine"
	"github.com/inngest/inngest/pkg/experimental/statestore"
	"github.com/inngest/inngest/pkg/experimental/statestore/cluster"
	"github.com/inngest/inngest/pkg/experimental/statestore/kvstore"
	stqueue "github.com/inngest/inngest/pkg/experimental/statestore/queue"
	"github.com/inngest/inngest/pkg/experimental/statestore/record"
	"github.com/inngest/inngest/pkg/experimental/statestore/record/engine"
	"github.com/inngest/inngest/pkg/experimental/statestore/sim"
	"github.com/oklog/ulid/v2"
	"github.com/stretchr/testify/require"
)

var flagConcLinSeeds = flag.Int("statestore.conclin.seeds", 2, "number of seeds per shard kind in TestGateClusterConcurrentLinearizability")

const (
	// concLinClients goroutines send operations at the same time.
	concLinClients = 6
	// concLinMaxOpsPerClient is a generous per-client safety cap so clients
	// keep running until stopClients closes across all 4 faults plus post-fault
	// traffic, while keeping porcupine checks fast (partitioned per key).
	concLinMaxOpsPerClient = 240
	// concLinWindowKeys keys are live at a time.  the window moves to new
	// keys after concLinOpsPerWindow operations, so each key gets about
	// 2*concLinOpsPerWindow/concLinWindowKeys operations from clients that
	// overlap.
	concLinWindowKeys   = 2
	concLinOpsPerWindow = 40
	concLinOpTimeout    = 3 * time.Second
	concLinCheckTimeout = 30 * time.Second
	// concLinRunTombTTL is the record tombstone TTL of the run engine.  a
	// create of a deleted run ID succeeds only after it.
	concLinRunTombTTL = time.Duration(engine.DefaultTombstoneTTLSec) * time.Second
)

// TestGateClusterConcurrentLinearizability runs concurrent clients against
// each shard kind on a 3-node RF=2 cluster while the test transfers a
// primary, partitions a follower, partitions a primary and crashes and
// restarts a primary.  porcupine checks the recorded history against a model
// of each kind.
func TestGateClusterConcurrentLinearizability(t *testing.T) {
	numSeeds := gateSeedCount("statestore.conclin.seeds", *flagConcLinSeeds, 1)
	for _, f := range allGateEngineFactories() {
		t.Run(f.Name(), func(t *testing.T) {
			for seedIdx := range numSeeds {
				seed := uint64(900_000 + seedIdx*7919 + int(f.Kind())*131)
				t.Run(fmt.Sprintf("seed_%d", seed), func(t *testing.T) {
					runGateConcurrentLinearizability(t, f, seed, seedIdx)
				})
			}
		})
	}
}

// concLinKind sends operations of one shard kind and gives the model that
// checks them.
type concLinKind interface {
	// do sends one operation on key and returns its input and output.
	// unknown is true when the outcome of the operation is not known.
	do(ctx context.Context, c *concLinClient, key int) (input, output any, unknown bool)
	model() porcupine.Model
}

// concLinKeyed is the porcupine input of every kind.  the history is checked
// per key.  linClass names the operation and its outcome for the test log.
type concLinKeyed interface {
	linKey() int
	linClass(output any) string
}

// concLinClient is the state of one client goroutine.
type concLinClient struct {
	id  int
	rng *rand.Rand
	// kvVer is the last KV version that this client saw for each key.
	kvVer map[int]uint64
	// qTok is the lease token of the last claim of this client on each key.
	qTok map[int]uint64
	// idemOwn is the run ID of the last claim that this client won on each
	// key.
	idemOwn map[int]ulid.ULID
	// err is the error of the last operation with an unknown outcome.
	err error
}

// concLinHistory records the operations of all clients.
type concLinHistory struct {
	mu    sync.Mutex
	start time.Time
	ops   []porcupine.Operation
	// open lists the operations with an unknown outcome.
	open []int
	// errs counts the errors of the operations with an unknown outcome.
	errs map[string]int
}

func (h *concLinHistory) now() int64 { return int64(time.Since(h.start)) }

func (h *concLinHistory) record(client int, in, out any, call, ret int64, unknown bool, err error) {
	h.mu.Lock()
	defer h.mu.Unlock()
	if unknown {
		h.open = append(h.open, len(h.ops))
		msg := "no error"
		if err != nil {
			msg = err.Error()
		}
		if len(msg) > 120 {
			msg = msg[:120]
		}
		h.errs[msg]++
	}
	h.ops = append(h.ops, porcupine.Operation{
		ClientId: client,
		Input:    in,
		Call:     call,
		Output:   out,
		Return:   ret,
	})
}

// finish moves the return time of each operation with an unknown outcome
// after every other event.  porcupine can then put the effect of the
// operation at any point after its call, or leave it out.
func (h *concLinHistory) finish() []porcupine.Operation {
	h.mu.Lock()
	defer h.mu.Unlock()
	var end int64
	for _, op := range h.ops {
		end = max(end, op.Call, op.Return)
	}
	for _, i := range h.open {
		h.ops[i].Return = end + 1
	}
	return slices.Clone(h.ops)
}

func concLinPartition(history []porcupine.Operation) [][]porcupine.Operation {
	byKey := make(map[int][]porcupine.Operation)
	var keys []int
	for _, op := range history {
		k := op.Input.(concLinKeyed).linKey()
		if _, ok := byKey[k]; !ok {
			keys = append(keys, k)
		}
		byKey[k] = append(byKey[k], op)
	}
	slices.Sort(keys)
	out := make([][]porcupine.Operation, 0, len(keys))
	for _, k := range keys {
		out = append(out, byKey[k])
	}
	return out
}

func runGateConcurrentLinearizability(t *testing.T, f gateEngineFactory, seed uint64, seedIdx int) {
	opts := gateClusterOpts{
		baseMS: 1_750_000_000_000,
		nodes: []gateNodeSpec{
			{ID: "n1", AZ: "az-a"},
			{ID: "n2", AZ: "az-b"},
			{ID: "n3", AZ: "az-c"},
		},
		rf:            2,
		partitionable: true,
	}
	f.ConfigureNode(&opts, 3)
	// queue maintenance collects item tombstones.  with no maintenance every
	// canceled item keeps its tombstone, so the model requires ErrCanceled for
	// each re-enqueue of a canceled item.
	tombGC := true
	if f.Kind() == cluster.ShardKindQueue && seedIdx%2 == 0 {
		opts.queueMaintInterval = 1000 * time.Hour
		tombGC = false
	}
	gc := newGateCluster(t, opts)
	ctx := context.Background()
	rng := sim.NewRand(seed)
	shardIDs := f.ShardIDs(gc.coord.Table())
	require.Len(t, shardIDs, 3)
	kind := newConcLinKind(t, f, gc, seed, tombGC)
	hist := &concLinHistory{
		start: time.Now(),
		errs:  make(map[string]int),
	}

	// client retries and commit waits use the sim clock.
	stopClock := make(chan struct{})
	clockDone := make(chan struct{})
	go func() {
		defer close(clockDone)
		for {
			select {
			case <-stopClock:
				return
			default:
			}
			gc.advanceClock(time.Millisecond)
			time.Sleep(250 * time.Microsecond)
		}
	}()
	defer func() {
		select {
		case <-stopClock:
		default:
			close(stopClock)
		}
		<-clockDone
	}()

	stopClients := make(chan struct{})
	var clients sync.WaitGroup
	var global atomic.Int64
	for i := range concLinClients {
		c := &concLinClient{
			id:      i,
			rng:     rand.New(rand.NewPCG(seed, uint64(i)+1)),
			kvVer:   make(map[int]uint64),
			qTok:    make(map[int]uint64),
			idemOwn: make(map[int]ulid.ULID),
		}
		clients.Add(1)
		go func() {
			defer clients.Done()
			runConcLinClient(ctx, kind, hist, c, &global, stopClients)
		}()
	}
	// a failed fault ends the test.  the clients stop before the cluster
	// closes.
	var stopOnce sync.Once
	stopAll := func() {
		stopOnce.Do(func() { close(stopClients) })
		clients.Wait()
	}
	defer stopAll()

	faults := []string{"transfer", "partition_follower", "partition_primary", "crash_primary"}
	for i := len(faults) - 1; i > 0; i-- {
		j := rng.IntN(i + 1)
		faults[i], faults[j] = faults[j], faults[i]
	}
	bootGen := make(map[string]int)
	var (
		opsPrevFault         int64
		opsAtFinalFaultStart int64
		opsAfterLastFault    int64
	)
	for i, fault := range faults {
		// Pace each fault after at least concLinOpsPerWindow operations since
		// the previous fault so clients remain active before, during, and after
		// every fault.
		opsBeforeWait := opsPrevFault
		target := opsBeforeWait + concLinOpsPerWindow
		waitStart := time.Now()
		for global.Load() < target && time.Since(waitStart) < 10*time.Second {
			time.Sleep(time.Millisecond)
		}
		opsAtFaultStart := global.Load()
		require.Greater(t, opsAtFaultStart, opsBeforeWait,
			"clients stopped before fault %d (%s)", i, fault)
		if i == len(faults)-1 {
			opsAtFinalFaultStart = opsAtFaultStart
		}
		switch fault {
		case "transfer":
			gateLinWaitFullRF(t, gc, ctx)
			gateLinTransferPrimary(t, gc, ctx, rng, shardIDs)
		case "partition_follower":
			require.True(t, gateLinPartitionAndHeal(t, gc, ctx, rng, shardIDs, false), "partition of a follower")
		case "partition_primary":
			require.True(t, gateLinPartitionAndHeal(t, gc, ctx, rng, shardIDs, true), "partition of a primary")
		case "crash_primary":
			gateLinCrashPrimaryAndRestart(t, gc, ctx, rng, shardIDs, bootGen)
		}
		opsAfterFault := global.Load()
		t.Logf("fault %s done: ops %d -> %d (prev %d)", fault, opsAtFaultStart, opsAfterFault, opsBeforeWait)
		opsPrevFault = opsAfterFault
		if i == len(faults)-1 {
			opsAfterLastFault = opsAfterFault
		}
	}
	postTarget := opsAfterLastFault + concLinOpsPerWindow
	waitStart := time.Now()
	for global.Load() < postTarget && time.Since(waitStart) < 10*time.Second {
		time.Sleep(time.Millisecond)
	}
	stopAll()
	totalOps := global.Load()
	require.Greater(t, totalOps, opsAtFinalFaultStart, "clients stopped before final fault completed")
	require.Greater(t, totalOps, opsAfterLastFault, "clients executed no post-fault operations after final fault")

	ops := hist.finish()
	unknown := len(hist.open)
	tally := make(map[string]int)
	for _, op := range ops {
		tally[op.Input.(concLinKeyed).linClass(op.Output)]++
	}
	t.Logf("%s history has %d operations, %d with an unknown outcome, in %s.  outcomes %v", f.Name(), len(ops), unknown, time.Since(hist.start), tally)
	t.Logf("%s errors of operations with an unknown outcome %v", f.Name(), hist.errs)
	require.GreaterOrEqual(t, len(ops), 100, "too few operations for a linearizability check")
	require.Less(t, unknown, len(ops)/2, "most operations have an unknown outcome")
	checkConcLinHistory(t, f.Name(), kind.model(), ops)
	if qk, ok := kind.(*queueLinKind); ok {
		verifyQueueQuiescedClaimability(t, ctx, gc, qk, ops)
	}
}

// verifyQueueQuiescedClaimability waits for the cluster to return to full RF
// after all client traffic stops, then verifies that every live unclaimed item
// (returned by QueueGetItem with !InProgress) is claimable via QueueClaimBatch
// and ackable via QueueAckLease. This closes the empty-claim blind spot in
// queueLinStep so ready-index or heap loss cannot go undetected.
func verifyQueueQuiescedClaimability(t *testing.T, ctx context.Context, gc *gateCluster, qk *queueLinKind, ops []porcupine.Operation) {
	t.Helper()
	gateLinWaitFullRF(t, gc, ctx)
	gc.sendAllReports(ctx)
	_, err := gc.client.RefreshTable(ctx)
	require.NoError(t, err)

	seen := make(map[int]struct{})
	keys := make([]int, 0)
	for _, op := range ops {
		k := op.Input.(concLinKeyed).linKey()
		if _, dup := seen[k]; !dup {
			seen[k] = struct{}{}
			keys = append(keys, k)
		}
	}
	slices.Sort(keys)

	verified := 0
	leased := 0
	for _, key := range keys {
		itemID, ptr, _ := qk.item(key)
		itemKey := stqueue.HashItemID(itemID)
		getCtx, getCancel := context.WithTimeout(ctx, 10*time.Second)
		it, getErr := gc.client.QueueGetItem(getCtx, stqueue.GetItemReq{
			ItemIDHash: itemKey,
			Pointer:    &ptr,
			GroupScope: ptr.Scope.L4,
		})
		getCancel()
		if errors.Is(getErr, stqueue.ErrNotFound) {
			continue
		}
		require.NoError(t, getErr, "quiesced QueueGetItem failed for key %d", key)
		if it.InProgress {
			leased++
			continue
		}

		claimCtx, claimCancel := context.WithTimeout(ctx, 10*time.Second)
		claimResp, claimErr := gc.client.QueueClaimBatch(claimCtx, stqueue.ClaimBatchReq{
			Pointer:    ptr,
			MaxItems:   1,
			LeaseTTLMS: 60_000,
			ClientID:   "clin-quiesced-verify",
		})
		claimCancel()
		require.NoError(t, claimErr, "quiesced QueueClaimBatch failed for live unclaimed key %d", key)
		require.Len(t, claimResp.Items, 1, "live unclaimed key %d was not claimable via QueueClaimBatch", key)
		claimed := claimResp.Items[0]
		require.Equal(t, itemKey, claimed.ItemIDHash, "quiesced QueueClaimBatch returned wrong item for key %d", key)
		require.Equal(t, it.Payload, claimed.Payload, "quiesced QueueClaimBatch payload mismatch for key %d", key)
		require.NotZero(t, claimed.LeaseToken, "quiesced QueueClaimBatch returned zero lease token for key %d", key)

		ackCtx, ackCancel := context.WithTimeout(ctx, 10*time.Second)
		ackErr := gc.client.QueueAckLease(ackCtx, stqueue.AckLeaseReq{
			ItemIDHash: itemKey,
			LeaseToken: claimed.LeaseToken,
			ClientID:   "clin-quiesced-verify",
		})
		ackCancel()
		require.NoError(t, ackErr, "quiesced QueueAckLease failed for key %d", key)

		checkCtx, checkCancel := context.WithTimeout(ctx, 10*time.Second)
		_, postAckErr := gc.client.QueueGetItem(checkCtx, stqueue.GetItemReq{
			ItemIDHash: itemKey,
			Pointer:    &ptr,
			GroupScope: ptr.Scope.L4,
		})
		checkCancel()
		require.ErrorIs(t, postAckErr, stqueue.ErrNotFound, "acked key %d still present in QueueGetItem", key)
		verified++
	}
	t.Logf("queue quiesced claimability check: verified=%d live unclaimed (claimed+acked), leased=%d, total_touched=%d", verified, leased, len(keys))
}

func runConcLinClient(ctx context.Context, kind concLinKind, hist *concLinHistory, c *concLinClient, global *atomic.Int64, stop <-chan struct{}) {
	vid := c.id
	for range concLinMaxOpsPerClient {
		select {
		case <-stop:
			return
		default:
		}
		g := global.Add(1)
		key := int(g/concLinOpsPerWindow) + c.rng.IntN(concLinWindowKeys)
		opCtx, cancel := context.WithTimeout(ctx, concLinOpTimeout)
		call := hist.now()
		c.err = nil
		in, out, unknown := kind.do(opCtx, c, key)
		ret := hist.now()
		cancel()
		hist.record(vid, in, out, call, ret, unknown, c.err)
		// an operation with an unknown outcome stays open to the end of the
		// history.  the next operations of this goroutine use a new client ID
		// so each client in the visualization has one open operation.
		if unknown {
			vid += concLinClients
		}
		time.Sleep(time.Duration(c.rng.IntN(8)) * time.Millisecond)
	}
}

// checkConcLinHistory fails the test when ops is not linearizable or when
// porcupine gives no answer before concLinCheckTimeout.  the visualization of
// a failed check goes to an HTML file in t.TempDir().
func checkConcLinHistory(t *testing.T, name string, model porcupine.Model, ops []porcupine.Operation) {
	t.Helper()
	start := time.Now()
	res, info := porcupine.CheckOperationsVerbose(model, ops, concLinCheckTimeout)
	t.Logf("%s porcupine result %s for %d operations in %s", name, res, len(ops), time.Since(start))
	if res == porcupine.Ok {
		return
	}
	path := filepath.Join(t.TempDir(), name+"-linearizability.html")
	if err := porcupine.VisualizePath(model, info, path); err != nil {
		t.Logf("porcupine visualization failed: %v", err)
	} else {
		t.Logf("porcupine visualization written to %s", path)
	}
	if res == porcupine.Illegal {
		concLinLogIllegalKey(t, model, ops)
		t.Fatalf("%s history of %d operations is not linearizable.  see %s", name, len(ops), path)
	}
	t.Fatalf("%s linearizability check of %d operations gave no answer in %s.  see %s", name, len(ops), concLinCheckTimeout, path)
}

// concLinLogIllegalKey logs, in call order, the operations of the first key
// whose history is not linearizable.  the HTML file in t.TempDir() is removed
// when the test ends, and this log stays.
func concLinLogIllegalKey(t *testing.T, model porcupine.Model, ops []porcupine.Operation) {
	t.Helper()
	for _, part := range model.Partition(ops) {
		if porcupine.CheckOperationsTimeout(model, part, concLinCheckTimeout) != porcupine.Illegal {
			continue
		}
		slices.SortFunc(part, func(a, b porcupine.Operation) int {
			return cmp.Compare(a.Call, b.Call)
		})
		for _, op := range part {
			t.Logf("client %d [%.3fms, %.3fms] %s", op.ClientId, float64(op.Call)/1e6, float64(op.Return)/1e6, model.DescribeOperation(op.Input, op.Output))
		}
		return
	}
}

// gateLinCrashPrimaryAndRestart crashes the primary of a random shard with
// power loss, waits for every shard to have an open primary on another node,
// then restarts the node and waits for every shard to be back at RF=2.
func gateLinCrashPrimaryAndRestart(t *testing.T, gc *gateCluster, ctx context.Context, rng *sim.Rand, shardIDs []uint32, bootGen map[string]int) {
	t.Helper()
	gateLinWaitFullRF(t, gc, ctx)
	sr, _ := gc.coord.Table().Shard(shardIDs[rng.IntN(len(shardIDs))])
	victim := sr.Primary
	require.NotEmpty(t, victim)
	gc.crashNode(victim, sim.PowerLossDropAll)
	for range 8 {
		gc.advanceClock(300 * time.Millisecond)
		gc.sendAllReports(ctx)
	}
	require.NoError(t, gc.ctrl.Step(ctx))
	var openTicks int
	waitUntilSim(t, gc.clk, 60*time.Second, fmt.Sprintf("primaries open after crash of %s", victim), func() bool {
		gc.advanceClock(25 * time.Millisecond)
		openTicks++
		if openTicks%10 == 0 {
			gc.sendAllReports(ctx)
			_ = gc.ctrl.Step(ctx)
		}
		for _, row := range gc.coord.Table().Shards {
			if row.Primary == "" || row.Primary == victim || row.MinCommittedTerm < row.Term {
				return false
			}
			n := gc.nodes[row.Primary]
			if n == nil {
				return false
			}
			rep := n.Replica(row.ShardID)
			if rep == nil || !rep.IsOpen() || rep.BuildReport().Epoch < row.Epoch {
				return false
			}
		}
		return true
	}, gc.shardDiag)
	gc.sendAllReports(ctx)
	_, err := gc.client.RefreshTable(ctx)
	require.NoError(t, err)

	if bootGen[victim] == 0 {
		bootGen[victim] = 1
	}
	bootGen[victim]++
	gc.restartNode(victim, fmt.Sprintf("%s-boot-%d", victim, bootGen[victim]))
	gc.sendAllReports(ctx)
	var healTicks int
	waitUntilSim(t, gc.clk, 60*time.Second, fmt.Sprintf("restarted %s rejoins all InSync sets", victim), func() bool {
		gc.advanceClock(10 * time.Millisecond)
		healTicks++
		if healTicks%10 == 0 {
			gc.sendAllReports(ctx)
			_ = gc.ctrl.Step(ctx)
		}
		for _, row := range gc.coord.Table().Shards {
			if len(row.InSync) != 2 || row.MinCommittedTerm != row.Term {
				return false
			}
			if slices.Contains(row.Replicas, victim) && !slices.Contains(row.InSync, victim) {
				return false
			}
		}
		return true
	}, gc.shardDiag)
	gc.sendAllReports(ctx)
	_, err = gc.client.RefreshTable(ctx)
	require.NoError(t, err)
}

func newConcLinKind(t *testing.T, f gateEngineFactory, gc *gateCluster, seed uint64, tombGC bool) concLinKind {
	t.Helper()
	switch f.Kind() {
	case cluster.ShardKindRun:
		return &runLinKind{
			gc:      gc,
			seed:    seed,
			startMS: gc.clk.NowMS(),
		}
	case cluster.ShardKindIdem:
		return &idemLinKind{
			gc: f.NewWorkload(t, gc, seed).(*idemGateWorkload),
		}
	case cluster.ShardKindKV:
		var tenant [32]byte
		copy(tenant[:], fmt.Sprintf("kv-clin-tenant-%d", seed))
		return &kvLinKind{
			gc:      gc,
			seed:    seed,
			tenant:  tenant,
			baseExp: gc.clk.NowMS() + (24 * time.Hour).Milliseconds(),
		}
	case cluster.ShardKindQueue:
		return &queueLinKind{
			gc:     gc,
			seed:   seed,
			tombGC: tombGC,
		}
	}
	t.Fatalf("no concurrent linearizability kind for %s", f.Name())
	return nil
}

// -----------------------------------------------------------------------------
// KV
// -----------------------------------------------------------------------------

const (
	kvLinGet uint8 = iota
	kvLinSet
	kvLinDelete
)

type kvLinInput struct {
	Key         int
	Op          uint8
	Val         string
	Exp         int64
	HasExpected bool
	Expected    uint64
}

func (in kvLinInput) linKey() int { return in.Key }

func (in kvLinInput) linClass(output any) string {
	out := output.(kvLinOutput)
	name := [...]string{"get", "set", "delete"}[in.Op]
	if in.HasExpected {
		name += "-cas"
	}
	switch {
	case out.Unknown:
		return name + ":unknown"
	case out.NotFound:
		return name + ":notfound"
	case out.Conflict:
		return name + ":conflict"
	}
	return name + ":ok"
}

type kvLinOutput struct {
	Unknown  bool
	NotFound bool
	Conflict bool
	Val      string
	Ver      uint64
	Exp      int64
}

// kvLinState is one value key.  Ver is zero when the key is present and a
// write with an unknown outcome set it.  every version of the key from now
// on is above Floor.
type kvLinState struct {
	Present bool
	Val     string
	Ver     uint64
	Exp     int64
	Floor   uint64
}

type kvLinKind struct {
	gc      *gateCluster
	seed    uint64
	tenant  [32]byte
	baseExp int64
	seq     atomic.Uint64
}

func (k *kvLinKind) key(key int) kvstore.Key {
	kk, err := kvstore.NewKey(k.tenant, kvstore.KindValue, "clin", fmt.Sprintf("k-%d-%d", k.seed, key))
	if err != nil {
		panic(err)
	}
	return kk
}

func (k *kvLinKind) do(ctx context.Context, c *concLinClient, key int) (any, any, bool) {
	kk := k.key(key)
	roll := c.rng.IntN(100)
	switch {
	case roll < 30:
		in := kvLinInput{
			Key: key,
			Op:  kvLinGet,
		}
		meta, val, err := k.gc.client.KVGet(ctx, kk)
		switch {
		case errors.Is(err, kvstore.ErrNotFound):
			return in, kvLinOutput{NotFound: true}, false
		case err != nil:
			c.err = err
			return in, kvLinOutput{Unknown: true}, true
		}
		c.kvVer[key] = meta.Version
		return in, kvLinOutput{
			Val: string(val),
			Ver: meta.Version,
			Exp: meta.ExpiresAtMS,
		}, false
	case roll < 78:
		n := k.seq.Add(1)
		in := kvLinInput{
			Key: key,
			Op:  kvLinSet,
			Val: fmt.Sprintf("v-%d-%d", c.id, n),
			Exp: k.baseExp + int64(n)*10,
		}
		req := kvstore.SetReq{
			Key:         kk,
			Value:       []byte(in.Val),
			ExpiresAtMS: in.Exp,
		}
		if c.rng.IntN(4) != 0 {
			in.HasExpected = true
			if c.rng.IntN(5) != 0 {
				in.Expected = c.kvVer[key]
			}
			req.Expected = new(in.Expected)
		}
		meta, err := k.gc.client.KVSet(ctx, req)
		switch {
		case errors.Is(err, kvstore.ErrConflict):
			return in, kvLinOutput{Conflict: true}, false
		case err != nil:
			c.err = err
			return in, kvLinOutput{Unknown: true}, true
		}
		c.kvVer[key] = meta.Version
		return in, kvLinOutput{
			Ver: meta.Version,
			Exp: meta.ExpiresAtMS,
		}, false
	default:
		in := kvLinInput{
			Key: key,
			Op:  kvLinDelete,
		}
		req := kvstore.DeleteReq{Key: kk}
		if c.rng.IntN(2) == 0 {
			in.HasExpected = true
			in.Expected = c.kvVer[key]
			req.Expected = new(in.Expected)
		}
		err := k.gc.client.KVDelete(ctx, req)
		switch {
		case errors.Is(err, kvstore.ErrConflict):
			return in, kvLinOutput{Conflict: true}, false
		case err != nil:
			c.err = err
			return in, kvLinOutput{Unknown: true}, true
		}
		c.kvVer[key] = 0
		return in, kvLinOutput{}, false
	}
}

// kvLinMatch reports whether the expected version of in matches s.  it
// returns 1 for a match, 0 for no match and -1 when s does not show it.
func kvLinMatch(s kvLinState, in kvLinInput) int {
	switch {
	case !in.HasExpected:
		return 1
	case !s.Present:
		if in.Expected == 0 {
			return 1
		}
		return 0
	case s.Ver != 0:
		if in.Expected == s.Ver {
			return 1
		}
		return 0
	case in.Expected == 0 || in.Expected <= s.Floor:
		return 0
	default:
		return -1
	}
}

// kvLinNextVer returns the version that a set of in on s writes, or zero when
// s does not show it.  an overwrite adds one to the version.  a new key gets a
// version above every earlier LSN of its shard.
func kvLinNextVer(s kvLinState, in kvLinInput, match int) uint64 {
	switch {
	case s.Present && s.Ver != 0:
		return s.Ver + 1
	case s.Present && match == -1:
		return in.Expected + 1
	default:
		return 0
	}
}

func kvLinSetState(s kvLinState, in kvLinInput, ver uint64) kvLinState {
	return kvLinState{
		Present: true,
		Val:     in.Val,
		Ver:     ver,
		Exp:     in.Exp,
		Floor:   max(s.Floor, ver),
	}
}

func kvLinStep(s kvLinState, in kvLinInput, out kvLinOutput) []any {
	switch in.Op {
	case kvLinGet:
		switch {
		case out.Unknown:
			return []any{s}
		case !s.Present:
			if out.NotFound {
				return []any{s}
			}
			return nil
		case out.NotFound || out.Val != s.Val || out.Exp != s.Exp:
			return nil
		case s.Ver != 0:
			if out.Ver != s.Ver {
				return nil
			}
			return []any{s}
		case out.Ver <= s.Floor:
			return nil
		}
		s.Ver = out.Ver
		s.Floor = max(s.Floor, out.Ver)
		return []any{s}
	case kvLinSet:
		m := kvLinMatch(s, in)
		next := kvLinNextVer(s, in, m)
		switch {
		case out.Unknown:
			if m == 0 {
				return []any{s}
			}
			return []any{s, kvLinSetState(s, in, next)}
		case out.Conflict:
			if m == 1 {
				return nil
			}
			return []any{s}
		case m == 0 || out.Exp != in.Exp:
			return nil
		case next != 0 && out.Ver != next:
			return nil
		case next == 0 && out.Ver <= s.Floor:
			return nil
		}
		return []any{kvLinSetState(s, in, out.Ver)}
	default:
		m := kvLinMatch(s, in)
		gone := kvLinState{
			Floor: max(s.Floor, s.Ver),
		}
		if m == -1 {
			gone.Floor = max(gone.Floor, in.Expected)
		}
		switch {
		case out.Unknown:
			if m == 0 || !s.Present {
				return []any{s}
			}
			return []any{s, gone}
		case out.Conflict:
			if m == 1 {
				return nil
			}
			return []any{s}
		case m == 0:
			return nil
		case !s.Present:
			return []any{s}
		}
		return []any{gone}
	}
}

func (k *kvLinKind) model() porcupine.Model {
	m := porcupine.NondeterministicModel{
		Partition: concLinPartition,
		Init: func() []any {
			return []any{kvLinState{}}
		},
		Step: func(state, input, output any) []any {
			return kvLinStep(state.(kvLinState), input.(kvLinInput), output.(kvLinOutput))
		},
		DescribeOperation: func(input, output any) string {
			in := input.(kvLinInput)
			out := output.(kvLinOutput)
			var o string
			switch {
			case out.Unknown:
				o = "unknown"
			case out.NotFound:
				o = "not found"
			case out.Conflict:
				o = "conflict"
			default:
				o = fmt.Sprintf("ok %q v%d exp=%d", out.Val, out.Ver, out.Exp)
			}
			exp := "any"
			if in.HasExpected {
				exp = fmt.Sprintf("v%d", in.Expected)
			}
			switch in.Op {
			case kvLinGet:
				return fmt.Sprintf("get(k%d) -> %s", in.Key, o)
			case kvLinSet:
				return fmt.Sprintf("set(k%d, %q, exp=%d, want=%s) -> %s", in.Key, in.Val, in.Exp, exp, o)
			}
			return fmt.Sprintf("delete(k%d, want=%s) -> %s", in.Key, exp, o)
		},
	}
	return m.ToModel()
}

// -----------------------------------------------------------------------------
// queue
// -----------------------------------------------------------------------------

const (
	queueLinEnqueue uint8 = iota
	queueLinGet
	queueLinClaim
	queueLinAck
	queueLinCancel
)

type queueLinInput struct {
	Key     int
	Op      uint8
	Payload string
	Token   uint64
	// TombGC is true when queue maintenance runs, so tombstone GC can remove
	// the tombstone of a canceled item before a re-enqueue.
	TombGC bool
}

func (in queueLinInput) linKey() int { return in.Key }

func (in queueLinInput) linClass(output any) string {
	out := output.(queueLinOutput)
	name := [...]string{"enqueue", "get", "claim", "ack", "cancel"}[in.Op]
	switch {
	case out.Unknown:
		return name + ":unknown"
	case out.NotFound:
		return name + ":notfound"
	case out.Duplicate:
		return name + ":duplicate"
	case out.Canceled:
		return name + ":canceled"
	case out.Invalid:
		return name + ":invalid"
	case in.Op == queueLinClaim && !out.Got:
		return name + ":empty"
	case in.Op == queueLinGet && out.InProgress:
		return name + ":leased"
	}
	return name + ":ok"
}

type queueLinOutput struct {
	Unknown    bool
	NotFound   bool
	Duplicate  bool
	Canceled   bool
	Invalid    bool
	Got        bool
	Foreign    bool
	InProgress bool
	Payload    string
	Token      uint64
}

const (
	queueLinAbsent uint8 = iota
	queueLinReady
	queueLinClaimed
	queueLinCanceledItem
)

// queueLinState is one item ID.  an acked item is absent.  Token is zero when
// the item is claimed by a claim with an unknown outcome.
type queueLinState struct {
	Phase   uint8
	Payload string
	Token   uint64
}

type queueLinKind struct {
	gc     *gateCluster
	seed   uint64
	tombGC bool
	seq    atomic.Uint64
}

// item returns the item ID, pointer and group of key.  each item has its own
// pointer, so a claim on the pointer can only return this item.
func (k *queueLinKind) item(key int) ([]byte, stqueue.PointerKey, [16]byte) {
	var scope stqueue.ScopePath
	binary.LittleEndian.PutUint64(scope.L1[0:8], k.seed)
	binary.LittleEndian.PutUint64(scope.L2[0:8], 2)
	binary.LittleEndian.PutUint64(scope.L3[0:8], 2)
	binary.LittleEndian.PutUint64(scope.L4[0:8], uint64(key%16)+1)
	binary.LittleEndian.PutUint64(scope.L4[8:16], k.seed)
	var groupID [16]byte
	binary.LittleEndian.PutUint64(groupID[0:8], k.seed)
	binary.LittleEndian.PutUint64(groupID[8:16], uint64(key)|1<<40)
	ptr := stqueue.PointerKey{
		Scope:     scope,
		BucketVer: 1,
		BucketID:  1,
		KeyHash:   uint64(1)<<61 | uint64(key),
	}
	return fmt.Appendf(nil, "clin-q-%d-%d", k.seed, key), ptr, groupID
}

func (k *queueLinKind) do(ctx context.Context, c *concLinClient, key int) (any, any, bool) {
	itemID, ptr, groupID := k.item(key)
	itemKey := stqueue.HashItemID(itemID)
	roll := c.rng.IntN(100)
	if roll >= 70 && roll < 96 && c.qTok[key] == 0 {
		roll = 0
	}
	switch {
	case roll < 30:
		in := queueLinInput{
			Key:     key,
			Op:      queueLinEnqueue,
			Payload: fmt.Sprintf("p-%d-%d", c.id, k.seq.Add(1)),
			TombGC:  k.tombGC,
		}
		_, err := k.gc.client.QueueEnqueue(ctx, stqueue.EnqueueReq{
			Pointer: ptr,
			ItemID:  itemID,
			GroupID: groupID,
			AtMS:    k.gc.clk.NowMS() - 1_000,
			Payload: []byte(in.Payload),
		})
		switch {
		case err == nil:
			return in, queueLinOutput{}, false
		case errors.Is(err, stqueue.ErrDuplicateItem):
			return in, queueLinOutput{Duplicate: true}, false
		case errors.Is(err, stqueue.ErrCanceled):
			return in, queueLinOutput{Canceled: true}, false
		}
		c.err = err
		return in, queueLinOutput{Unknown: true}, true
	case roll < 45:
		in := queueLinInput{
			Key: key,
			Op:  queueLinGet,
		}
		it, err := k.gc.client.QueueGetItem(ctx, stqueue.GetItemReq{
			ItemIDHash: itemKey,
			Pointer:    &ptr,
			GroupScope: ptr.Scope.L4,
		})
		switch {
		case errors.Is(err, stqueue.ErrNotFound):
			return in, queueLinOutput{NotFound: true}, false
		case err != nil:
			c.err = err
			return in, queueLinOutput{Unknown: true}, true
		}
		return in, queueLinOutput{
			Payload:    string(it.Payload),
			InProgress: it.InProgress,
			Token:      it.LeaseToken,
		}, false
	case roll < 70:
		in := queueLinInput{
			Key: key,
			Op:  queueLinClaim,
		}
		resp, err := k.gc.client.QueueClaimBatch(ctx, stqueue.ClaimBatchReq{
			Pointer:    ptr,
			MaxItems:   1,
			LeaseTTLMS: 3_600_000,
			ClientID:   fmt.Sprintf("clin-%d", c.id),
		})
		if err != nil {
			c.err = err
			return in, queueLinOutput{Unknown: true}, true
		}
		if len(resp.Items) == 0 {
			return in, queueLinOutput{}, false
		}
		it := resp.Items[0]
		out := queueLinOutput{
			Got:     true,
			Foreign: len(resp.Items) != 1 || it.ItemIDHash != itemKey,
			Payload: string(it.Payload),
			Token:   it.LeaseToken,
		}
		c.qTok[key] = it.LeaseToken
		return in, out, false
	case roll < 96:
		in := queueLinInput{
			Key:   key,
			Op:    queueLinAck,
			Token: c.qTok[key],
		}
		err := k.gc.client.QueueAckLease(ctx, stqueue.AckLeaseReq{
			ItemIDHash: itemKey,
			LeaseToken: in.Token,
			ClientID:   fmt.Sprintf("clin-%d", c.id),
		})
		switch {
		case err == nil:
			delete(c.qTok, key)
			return in, queueLinOutput{}, false
		case errors.Is(err, stqueue.ErrInvalidLease):
			delete(c.qTok, key)
			return in, queueLinOutput{Invalid: true}, false
		}
		c.err = err
		return in, queueLinOutput{Unknown: true}, true
	default:
		in := queueLinInput{
			Key: key,
			Op:  queueLinCancel,
		}
		err := k.gc.client.QueueCancelItem(ctx, stqueue.CancelItemReq{
			Pointer:    ptr,
			ItemIDHash: itemKey,
			GroupID:    groupID,
		})
		if err != nil {
			c.err = err
			return in, queueLinOutput{Unknown: true}, true
		}
		return in, queueLinOutput{}, false
	}
}

func queueLinStep(s queueLinState, in queueLinInput, out queueLinOutput) []any {
	ready := queueLinState{
		Phase:   queueLinReady,
		Payload: in.Payload,
	}
	switch in.Op {
	case queueLinEnqueue:
		switch s.Phase {
		case queueLinAbsent:
			switch {
			case out.Unknown:
				return []any{s, ready}
			case !out.Duplicate && !out.Canceled:
				return []any{ready}
			}
			return nil
		case queueLinReady, queueLinClaimed:
			if out.Unknown || out.Duplicate {
				return []any{s}
			}
			return nil
		default:
			// a canceled item keeps its tombstone until tombstone GC on the
			// primary removes it.  the re-enqueue gets ErrCanceled before and
			// succeeds after.
			switch {
			case out.Unknown && in.TombGC:
				return []any{s, ready}
			case out.Unknown || out.Canceled:
				return []any{s}
			case in.TombGC && !out.Duplicate:
				return []any{ready}
			}
			return nil
		}
	case queueLinGet:
		switch {
		case out.Unknown:
			return []any{s}
		case s.Phase == queueLinReady:
			if !out.NotFound && !out.InProgress && out.Payload == s.Payload {
				return []any{s}
			}
			return nil
		case s.Phase == queueLinClaimed:
			if out.NotFound || !out.InProgress || out.Payload != s.Payload || out.Token == 0 {
				return nil
			}
			if s.Token == 0 {
				s.Token = out.Token
			}
			if out.Token != s.Token {
				return nil
			}
			return []any{s}
		}
		if out.NotFound {
			return []any{s}
		}
		return nil
	case queueLinClaim:
		// a claim leases up to MaxItems due items.  it can return no item
		// while another claim of the item is staged and not committed, so an
		// empty claim leaves every state as it is.
		if !out.Unknown && !out.Got {
			return []any{s}
		}
		if s.Phase == queueLinReady {
			switch {
			case out.Unknown:
				return []any{s, queueLinState{
					Phase:   queueLinClaimed,
					Payload: s.Payload,
				}}
			case out.Got && !out.Foreign && out.Payload == s.Payload && out.Token != 0:
				return []any{queueLinState{
					Phase:   queueLinClaimed,
					Payload: s.Payload,
					Token:   out.Token,
				}}
			}
			return nil
		}
		if out.Unknown {
			return []any{s}
		}
		return nil
	case queueLinAck:
		if s.Phase != queueLinClaimed {
			if out.Unknown || out.Invalid {
				return []any{s}
			}
			return nil
		}
		tokenMatch := s.Token == 0 || s.Token == in.Token
		switch {
		case out.Unknown && tokenMatch:
			return []any{s, queueLinState{}}
		case out.Unknown:
			return []any{s}
		case out.Invalid:
			if s.Token == in.Token {
				return nil
			}
			return []any{s}
		case tokenMatch:
			return []any{queueLinState{}}
		}
		return nil
	default:
		canceled := queueLinState{
			Phase: queueLinCanceledItem,
		}
		if out.Unknown {
			return []any{s, canceled}
		}
		return []any{canceled}
	}
}

func (k *queueLinKind) model() porcupine.Model {
	m := porcupine.NondeterministicModel{
		Partition: concLinPartition,
		Init: func() []any {
			return []any{queueLinState{}}
		},
		Step: func(state, input, output any) []any {
			return queueLinStep(state.(queueLinState), input.(queueLinInput), output.(queueLinOutput))
		},
		DescribeOperation: func(input, output any) string {
			in := input.(queueLinInput)
			out := output.(queueLinOutput)
			var o string
			switch {
			case out.Unknown:
				o = "unknown"
			case out.NotFound:
				o = "not found"
			case out.Duplicate:
				o = "duplicate"
			case out.Canceled:
				o = "canceled"
			case out.Invalid:
				o = "invalid lease"
			case in.Op == queueLinClaim && !out.Got:
				o = "empty"
			case in.Op == queueLinClaim || in.Op == queueLinGet:
				o = fmt.Sprintf("%q leased=%v token=%d foreign=%v", out.Payload, out.InProgress || out.Got, out.Token, out.Foreign)
			default:
				o = "ok"
			}
			switch in.Op {
			case queueLinEnqueue:
				return fmt.Sprintf("enqueue(i%d, %q, gc=%v) -> %s", in.Key, in.Payload, in.TombGC, o)
			case queueLinGet:
				return fmt.Sprintf("get(i%d) -> %s", in.Key, o)
			case queueLinClaim:
				return fmt.Sprintf("claim(i%d) -> %s", in.Key, o)
			case queueLinAck:
				return fmt.Sprintf("ack(i%d, token=%d) -> %s", in.Key, in.Token, o)
			}
			return fmt.Sprintf("cancel(i%d) -> %s", in.Key, o)
		},
	}
	return m.ToModel()
}

// -----------------------------------------------------------------------------
// idem
// -----------------------------------------------------------------------------

const (
	idemLinClaim uint8 = iota
	idemLinLookup
	idemLinTombstone
)

type idemLinInput struct {
	Key int
	Op  uint8
	Run string
}

func (in idemLinInput) linKey() int { return in.Key }

func (in idemLinInput) linClass(output any) string {
	out := output.(idemLinOutput)
	name := [...]string{"claim", "lookup", "tombstone"}[in.Op]
	switch {
	case out.Unknown:
		return name + ":unknown"
	case in.Op == idemLinTombstone:
		return name + ":ok"
	}
	return fmt.Sprintf("%s:status%d", name, out.Status)
}

type idemLinOutput struct {
	Unknown bool
	Status  cluster.IdemClaimStatus
	Run     string
}

const (
	idemLinNone uint8 = iota
	idemLinExists
	idemLinTomb
)

type idemLinState struct {
	St  uint8
	Run string
}

type idemLinKind struct {
	gc  *idemGateWorkload
	seq atomic.Uint64
}

func (k *idemLinKind) name(key int) string {
	return fmt.Sprintf("clin-ik-%d-%d", k.gc.seed, key)
}

func (k *idemLinKind) freshRun() ulid.ULID {
	return gateRunID(uint64(k.gc.gc.clk.NowMS()), k.seq.Add(1)|1<<40).RunID
}

func (k *idemLinKind) do(ctx context.Context, c *concLinClient, key int) (any, any, bool) {
	name := k.name(key)
	roll := c.rng.IntN(100)
	switch {
	case roll < 45:
		runID := k.freshRun()
		in := idemLinInput{
			Key: key,
			Op:  idemLinClaim,
			Run: runID.String(),
		}
		gotID, st, err := k.gc.callIdemClaim(ctx, name, runID, 8)
		if err != nil {
			c.err = err
			return in, idemLinOutput{Unknown: true}, true
		}
		if gotID == runID {
			c.idemOwn[key] = runID
		}
		return in, idemLinOutput{
			Status: st,
			Run:    gotID.String(),
		}, false
	case roll < 87:
		in := idemLinInput{
			Key: key,
			Op:  idemLinLookup,
		}
		res, err := k.gc.gc.client.LookupKey(ctx, record.GlobalKeyRef{Namespace: k.gc.accountID, Key: name}, nil)
		if err != nil {
			c.err = err
			return in, idemLinOutput{Unknown: true}, true
		}
		out := idemLinOutput{
			Status: cluster.IdemClaimNotFound,
		}
		switch res.Status {
		case record.TTLKeyExists:
			out = idemLinOutput{
				Status: cluster.IdemClaimExists,
				Run:    res.Value.String(),
			}
		case record.TTLKeyTombstone:
			out = idemLinOutput{
				Status: cluster.IdemClaimTombstone,
				Run:    res.Value.String(),
			}
		}
		return in, out, false
	default:
		// a client tombstones with a run ID that it claimed or a new one.  a
		// run ID from a lookup can belong to a claim whose retry still runs,
		// and that claim then returns the tombstone.
		runID, ok := c.idemOwn[key]
		if !ok || c.rng.IntN(3) == 0 {
			runID = k.freshRun()
		}
		in := idemLinInput{
			Key: key,
			Op:  idemLinTombstone,
			Run: runID.String(),
		}
		if err := k.gc.callIdemTombstone(ctx, name, runID, 8); err != nil {
			c.err = err
			return in, idemLinOutput{Unknown: true}, true
		}
		return in, idemLinOutput{}, false
	}
}

func idemLinStep(s idemLinState, in idemLinInput, out idemLinOutput) []any {
	switch in.Op {
	case idemLinClaim:
		if s.St == idemLinNone {
			claimed := idemLinState{
				St:  idemLinExists,
				Run: in.Run,
			}
			switch {
			case out.Unknown:
				return []any{s, claimed}
			// a retry of a claim that committed returns Exists with its own
			// run ID.
			case (out.Status == cluster.IdemClaimCreated || out.Status == cluster.IdemClaimExists) && out.Run == in.Run:
				return []any{claimed}
			}
			return nil
		}
		want := cluster.IdemClaimExists
		if s.St == idemLinTomb {
			want = cluster.IdemClaimTombstone
		}
		if out.Unknown || (out.Status == want && out.Run == s.Run) {
			return []any{s}
		}
		return nil
	case idemLinLookup:
		switch {
		case out.Unknown:
			return []any{s}
		case s.St == idemLinNone && out.Status == cluster.IdemClaimNotFound:
			return []any{s}
		case s.St == idemLinExists && out.Status == cluster.IdemClaimExists && out.Run == s.Run:
			return []any{s}
		case s.St == idemLinTomb && out.Status == cluster.IdemClaimTombstone && out.Run == s.Run:
			return []any{s}
		}
		return nil
	default:
		// a tombstone changes a missing key or a key of the same run ID.  it
		// leaves a key of another run ID as it is.
		next := s
		if s.St == idemLinNone || s.Run == in.Run {
			next = idemLinState{
				St:  idemLinTomb,
				Run: in.Run,
			}
		}
		if out.Unknown && next != s {
			return []any{s, next}
		}
		return []any{next}
	}
}

func (k *idemLinKind) model() porcupine.Model {
	m := porcupine.NondeterministicModel{
		Partition: concLinPartition,
		Init: func() []any {
			return []any{idemLinState{}}
		},
		Step: func(state, input, output any) []any {
			return idemLinStep(state.(idemLinState), input.(idemLinInput), output.(idemLinOutput))
		},
		DescribeOperation: func(input, output any) string {
			in := input.(idemLinInput)
			out := output.(idemLinOutput)
			o := fmt.Sprintf("status=%d run=%s", out.Status, out.Run)
			if out.Unknown {
				o = "unknown"
			}
			switch in.Op {
			case idemLinClaim:
				return fmt.Sprintf("claim(k%d, %s) -> %s", in.Key, in.Run, o)
			case idemLinLookup:
				return fmt.Sprintf("lookup(k%d) -> %s", in.Key, o)
			}
			if !out.Unknown {
				o = "ok"
			}
			return fmt.Sprintf("tombstone(k%d, %s) -> %s", in.Key, in.Run, o)
		},
	}
	return m.ToModel()
}

// -----------------------------------------------------------------------------
// run records
// -----------------------------------------------------------------------------

const (
	runLinCreate uint8 = iota
	runLinAppend
	runLinRead
	runLinDelete
)

// runLinSlots is the number of item IDs that clients append to.
const runLinSlots = 4

type runLinInput struct {
	Key  int
	Op   uint8
	Meta string
	Slot int
	Data string
	// Reuse is true when the run tombstone TTL passed since the phase
	// started, so a create of a deleted run ID can succeed.
	Reuse bool
}

func (in runLinInput) linKey() int { return in.Key }

func (in runLinInput) linClass(output any) string {
	out := output.(runLinOutput)
	name := [...]string{"create", "append", "read", "delete"}[in.Op]
	switch {
	case out.Unknown:
		return name + ":unknown"
	case out.NotFound:
		return name + ":notfound"
	case out.Exists:
		return name + ":exists"
	case out.Tombstoned:
		return name + ":tombstoned"
	}
	return name + ":ok"
}

type runLinOutput struct {
	Unknown    bool
	NotFound   bool
	Exists     bool
	Tombstoned bool
	Meta       string
	Items      [runLinSlots]string
	// Extra is true when a read returned an item ID that no client wrote.
	Extra bool
}

const (
	runLinNone uint8 = iota
	runLinLive
	runLinDeleted
)

type runLinState struct {
	Phase uint8
	Meta  string
	Items [runLinSlots]string
}

type runLinKind struct {
	gc      *gateCluster
	seed    uint64
	startMS int64
	seq     atomic.Uint64
}

func (k *runLinKind) id(key int) ulid.ULID {
	return gateRunID(1_750_000_000_000, k.seed<<20|uint64(key)).RunID
}

func (k *runLinKind) do(ctx context.Context, c *concLinClient, key int) (any, any, bool) {
	id := k.id(key)
	roll := c.rng.IntN(100)
	switch {
	case roll < 20:
		in := runLinInput{
			Key:   key,
			Op:    runLinCreate,
			Meta:  fmt.Sprintf(`{"c":%d,"n":%d}`, c.id, k.seq.Add(1)),
			Reuse: k.gc.clk.NowMS()-k.startMS >= concLinRunTombTTL.Milliseconds(),
		}
		secs, err := k.gc.client.CreateRecord(ctx, record.CreateRecordReq{
			ID: id,
			Meta: record.RecordMeta{
				ID:   id,
				Body: []byte(in.Meta),
			},
			Events: [][]byte{[]byte(`{"name":"clin"}`)},
		})
		switch {
		case err == nil:
			return in, runLinOutput{}, false
		case errors.Is(err, statestore.ErrAlreadyExists):
			return in, runLinOutput{
				Exists: true,
				Meta:   string(secs.Meta.Body),
			}, false
		case errors.Is(err, statestore.ErrTombstoned):
			return in, runLinOutput{Tombstoned: true}, false
		}
		c.err = err
		return in, runLinOutput{Unknown: true}, true
	case roll < 57:
		in := runLinInput{
			Key:  key,
			Op:   runLinAppend,
			Slot: c.rng.IntN(runLinSlots),
			Data: fmt.Sprintf("d-%d-%d", c.id, k.seq.Add(1)),
		}
		_, err := k.gc.client.AppendItem(ctx, record.AppendItemReq{
			ID:     id,
			ItemID: fmt.Sprintf("s%d", in.Slot),
			Data:   []byte(in.Data),
		})
		switch {
		case err == nil:
			return in, runLinOutput{}, false
		case errors.Is(err, statestore.ErrDuplicateItem), errors.Is(err, statestore.ErrAlreadyExists):
			return in, runLinOutput{Exists: true}, false
		case errors.Is(err, statestore.ErrNotFound), errors.Is(err, statestore.ErrTombstoned):
			return in, runLinOutput{NotFound: true}, false
		}
		c.err = err
		return in, runLinOutput{Unknown: true}, true
	case roll < 94:
		in := runLinInput{
			Key: key,
			Op:  runLinRead,
		}
		secs, err := k.gc.client.LoadSections(ctx, id, record.SectionAll)
		switch {
		case errors.Is(err, statestore.ErrNotFound), errors.Is(err, statestore.ErrTombstoned):
			return in, runLinOutput{NotFound: true}, false
		case err != nil:
			c.err = err
			return in, runLinOutput{Unknown: true}, true
		}
		out := runLinOutput{
			Meta: string(secs.Meta.Body),
		}
		for itemID, data := range secs.Items {
			var slot int
			if _, err := fmt.Sscanf(itemID, "s%d", &slot); err != nil || slot < 0 || slot >= runLinSlots || itemID != fmt.Sprintf("s%d", slot) {
				out.Extra = true
				continue
			}
			out.Items[slot] = string(data)
		}
		return in, out, false
	default:
		in := runLinInput{
			Key: key,
			Op:  runLinDelete,
		}
		err := k.gc.client.DeleteRecord(ctx, record.DeleteRecordReq{ID: id})
		switch {
		case err == nil:
			return in, runLinOutput{}, false
		case errors.Is(err, statestore.ErrNotFound), errors.Is(err, statestore.ErrTombstoned):
			return in, runLinOutput{NotFound: true}, false
		}
		c.err = err
		return in, runLinOutput{Unknown: true}, true
	}
}

func runLinStep(s runLinState, in runLinInput, out runLinOutput) []any {
	switch in.Op {
	case runLinCreate:
		live := runLinState{
			Phase: runLinLive,
			Meta:  in.Meta,
		}
		switch s.Phase {
		case runLinNone:
			switch {
			case out.Unknown:
				return []any{s, live}
			case !out.Exists && !out.Tombstoned:
				return []any{live}
			}
			return nil
		case runLinLive:
			if out.Unknown || (out.Exists && (out.Meta == "" || out.Meta == s.Meta)) {
				return []any{s}
			}
			return nil
		default:
			switch {
			case out.Unknown && in.Reuse:
				return []any{s, live}
			case out.Unknown || out.Tombstoned:
				return []any{s}
			case in.Reuse && !out.Exists:
				return []any{live}
			}
			return nil
		}
	case runLinAppend:
		if s.Phase != runLinLive {
			if out.Unknown || out.NotFound {
				return []any{s}
			}
			return nil
		}
		if s.Items[in.Slot] != "" {
			if out.Unknown || out.Exists {
				return []any{s}
			}
			return nil
		}
		next := s
		next.Items[in.Slot] = in.Data
		switch {
		case out.Unknown:
			return []any{s, next}
		// the client retries an append after a lost reply.  the retry of an
		// append that committed returns ErrDuplicateItem.
		case !out.NotFound:
			return []any{next}
		}
		return nil
	case runLinRead:
		switch {
		case out.Unknown:
			return []any{s}
		case s.Phase != runLinLive:
			if out.NotFound {
				return []any{s}
			}
			return nil
		case out.NotFound || out.Extra || out.Meta != s.Meta || out.Items != s.Items:
			return nil
		}
		return []any{s}
	default:
		if s.Phase != runLinLive {
			return []any{s}
		}
		deleted := runLinState{
			Phase: runLinDeleted,
		}
		if out.Unknown {
			return []any{s, deleted}
		}
		// the client retries a delete after a lost reply.  the retry of a
		// delete that committed returns ErrNotFound.
		return []any{deleted}
	}
}

func (k *runLinKind) model() porcupine.Model {
	m := porcupine.NondeterministicModel{
		Partition: concLinPartition,
		Init: func() []any {
			return []any{runLinState{}}
		},
		Step: func(state, input, output any) []any {
			return runLinStep(state.(runLinState), input.(runLinInput), output.(runLinOutput))
		},
		DescribeOperation: func(input, output any) string {
			in := input.(runLinInput)
			out := output.(runLinOutput)
			var o string
			switch {
			case out.Unknown:
				o = "unknown"
			case out.NotFound:
				o = "not found"
			case out.Exists:
				o = fmt.Sprintf("exists %s", out.Meta)
			case out.Tombstoned:
				o = "tombstoned"
			case in.Op == runLinRead:
				o = fmt.Sprintf("%s items=%q extra=%v", out.Meta, out.Items, out.Extra)
			default:
				o = "ok"
			}
			switch in.Op {
			case runLinCreate:
				return fmt.Sprintf("create(r%d, %s, reuse=%v) -> %s", in.Key, in.Meta, in.Reuse, o)
			case runLinAppend:
				return fmt.Sprintf("append(r%d, s%d, %s) -> %s", in.Key, in.Slot, in.Data, o)
			case runLinRead:
				return fmt.Sprintf("read(r%d) -> %s", in.Key, o)
			}
			return fmt.Sprintf("delete(r%d) -> %s", in.Key, o)
		},
	}
	return m.ToModel()
}
