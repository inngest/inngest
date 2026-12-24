package cluster

import (
	"context"
	"slices"
	"sort"
	"sync/atomic"
	"time"

	"github.com/inngest/inngest/pkg/constraintapi/cluster/internal/storemetrics"
	"github.com/inngest/inngest/pkg/telemetry/metrics"
)

const (
	// metricsEvery is how often a node sends its metrics.
	metricsEvery = time.Second
	// usageEvery is how many metric rounds pass between two counts of the
	// leases and idempotency records.  a count walks every lease of every
	// shard this node leads.
	usageEvery = 10
)

// opNames is the operation tag of a request by Op.  0 is an op this node
// does not know.
var opNames = [...]string{"unknown", "acquire", "extend", "release", "check", "set_capacity", "adjust_capacity", "get_capacity", "release_semaphore", "add_lease_constraints"}

// levelNames is the commit level tag by constraintapi.CommitLevel.  none is
// an operation that has no commit level.
var levelNames = [...]string{"default", "primary", "two", "all", "none"}

const levelNone = len(levelNames) - 1

// resultNames is the result tag of an answered request.
var resultNames = [...]string{"ok", "not_primary", "retryable", "user_error", "error"}

const (
	resultOK = iota
	resultNotPrimary
	resultRetryable
	resultUserError
	resultError
)

// classCount is the number of pairs of operation and commit level.  a set
// of them fits in one uint64.
const classCount = len(opNames) * len(levelNames)

// requestClass returns the index of the operation and commit level of q.
func requestClass(q *Request) int {
	op := int(q.Op)
	if op >= len(opNames) {
		op = 0
	}
	level := levelNone
	switch {
	case q.Op == OpAcquire && q.Acquire != nil:
		level = int(q.Acquire.CommitLevel)
	case (q.Op == OpExtend || q.Op == OpAddLeaseConstraints) && q.Extend != nil:
		level = int(q.Extend.CommitLevel)
	case q.Op == OpRelease && q.Release != nil:
		level = int(q.Release.CommitLevel)
	}
	return op*len(levelNames) + min(level, levelNone)
}

func responseResult(p *Response) int {
	switch e := p.Err; {
	case e == nil:
		return resultOK
	case e.NotPrimary != nil:
		return resultNotPrimary
	case e.User:
		return resultUserError
	case e.Retryable:
		return resultRetryable
	}
	return resultError
}

// requestTally counts the requests of one client stream until the end of a
// frame.  only the goroutine that reads the stream uses it, so a request
// adds to it with no atomic.
type requestTally struct {
	counts  [classCount][len(resultNames)]int64
	touched uint64
}

func (t *requestTally) add(class, result int) {
	t.counts[class][result]++
	t.touched |= 1 << class
}

// flush adds the tally to the node's counters and empties it.
func (t *requestTally) flush(m *nodeMetrics) {
	storemetrics.Bits(t.touched, func(c int) {
		for r, n := range t.counts[c] {
			if n != 0 {
				m.requests[c][r].Add(n)
				t.counts[c][r] = 0
			}
		}
	})
	t.touched = 0
}

// the rare events of a node.
var (
	evSlowCommits = &storemetrics.Event{
		Add: metrics.IncrConstraintStoreSlowCommitsCounter,
	}
	evFollowerRemovals = &storemetrics.Event{
		Add:  metrics.IncrConstraintStoreFollowerRemovalsCounter,
		Tag1: "reason",
	}
	evFences = &storemetrics.Event{
		Add:  metrics.IncrConstraintStoreFencesCounter,
		Tag1: "result",
	}
	evStateTransfers = &storemetrics.Event{
		Add:  metrics.IncrConstraintStoreStateTransfersCounter,
		Tag1: "stage",
	}
	evStateTransferBytes = &storemetrics.Event{
		Add: metrics.IncrConstraintStoreStateTransferBytesCounter,
	}
	evTailEvictions = &storemetrics.Event{
		Add:  metrics.IncrConstraintStoreTailEvictionsCounter,
		Tag1: "reason",
	}
	evTailTooShort = &storemetrics.Event{
		Add:  metrics.IncrConstraintStoreTailTooShortCounter,
		Tag1: "reason",
	}
	evFailStops = &storemetrics.Event{
		Add:  metrics.IncrConstraintStoreFailStopsCounter,
		Tag1: "reason",
	}
)

// nodeMetrics is the metrics of one node.  the request path adds to atomics
// only.  reportMetrics sends everything once a second.
type nodeMetrics struct {
	requests    [classCount][len(resultNames)]atomic.Int64
	reqDuration [classCount]storemetrics.Hist
	frameSize   storemetrics.Hist
	// commitWaits is the answers that waited for followers, by whether the
	// wait failed.
	commitWaits [2]atomic.Int64
	inFlight    atomic.Int64
	streams     atomic.Int64

	events storemetrics.Events

	reqDurationHist  [classCount]*metrics.PreparedHistogram
	frameSizeHist    *metrics.PreparedHistogram
	lagRecordsHist   *metrics.PreparedHistogram
	lagHist          *metrics.PreparedHistogram
	replicationDelay *metrics.PreparedHistogram
	transferDuration *metrics.PreparedHistogram
}

// prepare builds the histograms.  a histogram that fails to build stays nil
// and its observations are dropped.
func (m *nodeMetrics) prepare(ctx context.Context) {
	opt := func(tags map[string]any) metrics.HistogramOpt {
		return metrics.HistogramOpt{
			PkgName: storemetrics.PkgName,
			Tags:    tags,
		}
	}
	for c := range classCount {
		m.reqDurationHist[c], _ = metrics.PrepareConstraintStoreServerRequestDuration(ctx, opt(map[string]any{
			"operation":    opNames[c/len(levelNames)],
			"commit_level": levelNames[c%len(levelNames)],
		}))
	}
	m.frameSizeHist, _ = metrics.PrepareConstraintStoreServerFrameRequests(ctx, opt(nil))
	m.lagRecordsHist, _ = metrics.PrepareConstraintStoreFollowerLagRecords(ctx, opt(nil))
	m.lagHist, _ = metrics.PrepareConstraintStoreFollowerLag(ctx, opt(nil))
	m.replicationDelay, _ = metrics.PrepareConstraintStoreReplicationDelay(ctx, opt(nil))
	m.transferDuration, _ = metrics.PrepareConstraintStoreStateTransferDuration(ctx, opt(nil))
}

// answered records n answers of the classes in classes, sent at once for a
// frame that arrived at start.  waited is -1 for answers that did not wait
// for followers, 0 for a wait that succeeded and 1 for one that failed.
func (m *nodeMetrics) answered(classes uint64, start time.Time, n, waited int) {
	if n == 0 {
		return
	}
	us := time.Since(start).Microseconds()
	storemetrics.Bits(classes, func(c int) {
		m.reqDuration[c].Observe(metrics.ConstraintStoreLatencyBoundaries, us)
	})
	m.inFlight.Add(-int64(n))
	if waited >= 0 {
		m.commitWaits[waited].Add(int64(n))
	}
}

// shardGauges is what one metric round reads from the replicas of a node.
type shardGauges struct {
	// roles counts the replicas by replicaMode.
	roles           [4]int64
	primaryNotOpen  int64
	underReplicated int64
	singleCopy      int64
	transferring    int64
	pending         int64
	pendingOldest   time.Duration
	tailBytes       int64
	lagRecordsMax   uint64
	lagMax          time.Duration
	// lags has one entry for every follower of a shard this node leads
	// that is in sync or that the primary waits on.
	lags []followerLag
}

type followerLag struct {
	records uint64
	age     time.Duration
}

// shardGauges reads the replicas of this node and the rows the node's table
// has for them.
func (n *Node) shardGauges(now time.Time) shardGauges {
	tbl := n.table.Load()
	me := n.cfg.Name
	n.mu.Lock()
	replicas := make([]*replica, 0, len(n.replicas))
	for _, r := range n.replicas {
		replicas = append(replicas, r)
	}
	n.mu.Unlock()

	var g shardGauges
	for _, r := range replicas {
		r.mu.Lock()
		mode, transferring, rep := r.mode, r.transferring, r.rep
		r.mu.Unlock()
		g.roles[mode]++
		if transferring {
			g.transferring++
		}
		g.tailBytes += int64(r.tail.bytesUsed())
		if r.shard < len(tbl.Shards) {
			row := tbl.Shards[r.shard]
			if row.Primary == me {
				if !r.open.Load() {
					g.primaryNotOpen++
				}
				if len(row.InSync) < tbl.RF {
					g.underReplicated++
				}
				if tbl.RF > 1 && len(row.InSync) == 1 {
					g.singleCopy++
				}
			}
		}
		if rep != nil {
			rep.lagGauges(now, &g)
		}
	}
	return g
}

// lagGauges adds the pending drain cycles and the lag of every follower the
// primary waits on.  the age of a lag is the age of the oldest drain cycle
// with a record the follower does not have.
func (rp *replicator) lagGauges(now time.Time, g *shardGauges) {
	rp.mu.Lock()
	defer rp.mu.Unlock()
	if rp.stopped {
		return
	}
	g.pending += int64(len(rp.pending))
	if len(rp.pending) > 0 {
		g.pendingOldest = max(g.pendingOldest, now.Sub(rp.pending[0].at))
	}
	lag := func(node string) {
		var fl followerLag
		if acked := rp.acks[node]; acked < rp.lastLSN {
			fl.records = rp.lastLSN - acked
			i := sort.Search(len(rp.pending), func(i int) bool { return rp.pending[i].lsn > acked })
			if i < len(rp.pending) {
				fl.age = now.Sub(rp.pending[i].at)
			}
		}
		g.lags = append(g.lags, fl)
		g.lagRecordsMax = max(g.lagRecordsMax, fl.records)
		g.lagMax = max(g.lagMax, fl.age)
	}
	me := rp.r.n.cfg.Name
	for _, node := range rp.row.InSync {
		if node != me {
			lag(node)
		}
	}
	for node := range rp.expanding {
		if !slices.Contains(rp.row.InSync, node) {
			lag(node)
		}
	}
}

// usage counts the leases and the idempotency records of every shard this
// node is the open primary of.  a follower has copies of the same records.
func (n *Node) usage() (leases, idempotency int64) {
	n.mu.Lock()
	replicas := make([]*replica, 0, len(n.replicas))
	for _, r := range n.replicas {
		replicas = append(replicas, r)
	}
	n.mu.Unlock()
	for _, r := range replicas {
		if !r.open.Load() {
			continue
		}
		if mgr := r.mgr.Load(); mgr != nil {
			l, i := mgr.Usage()
			leases += int64(l)
			idempotency += int64(i)
		}
	}
	return leases, idempotency
}

// reportMetrics sends the node's metrics every metricsEvery until the node
// closes.  the last round after the close sends zeros for the shards, so a
// process that goes on running does not show the last values of a closed
// node.
func (n *Node) reportMetrics() {
	defer n.wg.Done()
	ctx := context.Background()
	tick := time.NewTicker(metricsEvery)
	defer tick.Stop()
	for round := 0; ; round++ {
		select {
		case <-tick.C:
			n.flushMetrics(ctx, true, round%usageEvery == 0)
		case <-n.ctx.Done():
			n.flushMetrics(ctx, false, true)
			return
		}
	}
}

func (n *Node) flushMetrics(ctx context.Context, open, usage bool) {
	m := &n.metrics
	gauge := func(fn func(context.Context, int64, metrics.GaugeOpt), v int64, tags map[string]any) {
		fn(ctx, v, metrics.GaugeOpt{
			PkgName: storemetrics.PkgName,
			Tags:    tags,
		})
	}
	counter := func(fn func(context.Context, int64, metrics.CounterOpt), v int64, tags map[string]any) {
		if v != 0 {
			fn(ctx, v, metrics.CounterOpt{
				PkgName: storemetrics.PkgName,
				Tags:    tags,
			})
		}
	}
	b2i := func(b bool) int64 {
		if b {
			return 1
		}
		return 0
	}

	gauge(metrics.GaugeConstraintStoreNodeOpen, b2i(open), nil)
	gauge(metrics.GaugeConstraintStoreNodeDraining, b2i(n.draining.Load()), nil)
	gauge(metrics.GaugeConstraintStoreNodeReplaced, b2i(n.removed.Load()), nil)
	gauge(metrics.GaugeConstraintStoreNodeStartTime, n.started.Unix(), nil)

	var g shardGauges
	if open {
		g = n.shardGauges(time.Now())
		n.mu.Lock()
		for _, r := range n.replicas {
			size, age := r.tail.takeEvictions()
			m.events.Add(evTailEvictions, int64(size), "size", "")
			m.events.Add(evTailEvictions, int64(age), "age", "")
		}
		n.mu.Unlock()
	}
	for mode, count := range g.roles {
		gauge(metrics.GaugeConstraintStoreShards, count, map[string]any{"role": replicaMode(mode).role()})
	}
	gauge(metrics.GaugeConstraintStoreShardsPrimaryNotOpen, g.primaryNotOpen, nil)
	gauge(metrics.GaugeConstraintStoreShardsUnderReplicated, g.underReplicated, nil)
	gauge(metrics.GaugeConstraintStoreShardsSingleCopy, g.singleCopy, nil)
	gauge(metrics.GaugeConstraintStoreShardsTransferring, g.transferring, nil)
	gauge(metrics.GaugeConstraintStoreCommitPending, g.pending, nil)
	gauge(metrics.GaugeConstraintStoreCommitPendingOldest, g.pendingOldest.Milliseconds(), nil)
	gauge(metrics.GaugeConstraintStoreTailBytes, g.tailBytes, nil)
	gauge(metrics.GaugeConstraintStoreFollowerLagRecordsMax, int64(g.lagRecordsMax), nil)
	gauge(metrics.GaugeConstraintStoreFollowerLagMax, g.lagMax.Milliseconds(), nil)
	for _, l := range g.lags {
		if m.lagRecordsHist != nil {
			m.lagRecordsHist.Record(ctx, int64(l.records))
		}
		if m.lagHist != nil {
			m.lagHist.RecordDuration(ctx, l.age)
		}
	}
	if usage {
		var leases, idem int64
		if open {
			leases, idem = n.usage()
		}
		gauge(metrics.GaugeConstraintStoreLeases, leases, nil)
		gauge(metrics.GaugeConstraintStoreIdempotencyRecords, idem, nil)
	}

	for c := range classCount {
		for r := range resultNames {
			counter(metrics.IncrConstraintStoreServerRequestsCounter, m.requests[c][r].Swap(0), map[string]any{
				"operation":    opNames[c/len(levelNames)],
				"commit_level": levelNames[c%len(levelNames)],
				"result":       resultNames[r],
			})
		}
		m.reqDuration[c].Flush(ctx, metrics.ConstraintStoreLatencyBoundaries, m.reqDurationHist[c])
	}
	m.frameSize.Flush(ctx, metrics.ConstraintStoreFrameBoundaries, m.frameSizeHist)
	counter(metrics.IncrConstraintStoreServerCommitWaitsCounter, m.commitWaits[0].Swap(0), map[string]any{"result": "ok"})
	counter(metrics.IncrConstraintStoreServerCommitWaitsCounter, m.commitWaits[1].Swap(0), map[string]any{"result": "failed"})
	gauge(metrics.GaugeConstraintStoreServerRequestsInFlight, m.inFlight.Load(), nil)
	gauge(metrics.GaugeConstraintStoreServerStreams, m.streams.Load(), nil)
	m.events.Flush(ctx)
}

// clientSampleEvery is how many client calls share one latency
// observation.  a histogram observation costs more than an atomic add, and
// one call in 64 gives the same percentiles at a client's rates.
const clientSampleEvery = 64

// the reasons a client attempt gets no usable answer.
const (
	retryNotPrimary = iota
	retrySendFailed
	retryNoPrimary
	retryNoTable
	retryQueueFull
	retryFastSwitch
)

var retryNames = [...]string{"not_primary", "send_failed", "no_primary", "no_table", "queue_full", "fast_switch"}

const (
	refreshUpdated = iota
	refreshNotFound
)

var refreshNames = [...]string{"updated", "not_found"}

// clientMetrics is the metrics of one Client.  a call adds to atomics only.
type clientMetrics struct {
	retries     [len(retryNames)]atomic.Int64
	unavailable [len(opNames)]atomic.Int64
	refreshes   [len(refreshNames)]atomic.Int64
	duration    [len(opNames)]storemetrics.Hist

	durationHist [len(opNames)]*metrics.PreparedHistogram
}

func (m *clientMetrics) prepare(ctx context.Context) {
	for op := range opNames {
		m.durationHist[op], _ = metrics.PrepareConstraintStoreClientRequestDuration(ctx, metrics.HistogramOpt{
			PkgName: storemetrics.PkgName,
			Tags:    map[string]any{"operation": opNames[op]},
		})
	}
}

// reportMetrics sends the client's metrics every metricsEvery until Close,
// and once more after it.
func (c *Client) reportMetrics() {
	ctx := context.Background()
	tick := time.NewTicker(metricsEvery)
	defer tick.Stop()
	for {
		select {
		case <-tick.C:
			c.metrics.flush(ctx)
		case <-c.stop:
			c.metrics.flush(ctx)
			return
		}
	}
}

func (m *clientMetrics) flush(ctx context.Context) {
	counter := func(fn func(context.Context, int64, metrics.CounterOpt), v int64, tag, value string) {
		if v != 0 {
			fn(ctx, v, metrics.CounterOpt{
				PkgName: storemetrics.PkgName,
				Tags:    map[string]any{tag: value},
			})
		}
	}
	for i, name := range retryNames {
		counter(metrics.IncrConstraintStoreClientRetriesCounter, m.retries[i].Swap(0), "reason", name)
	}
	for i, name := range refreshNames {
		counter(metrics.IncrConstraintStoreClientTableRefreshesCounter, m.refreshes[i].Swap(0), "result", name)
	}
	for op, name := range opNames {
		counter(metrics.IncrConstraintStoreClientUnavailableCounter, m.unavailable[op].Swap(0), "operation", name)
		m.duration[op].Flush(ctx, metrics.ConstraintStoreLatencyBoundaries, m.durationHist[op])
	}
}
