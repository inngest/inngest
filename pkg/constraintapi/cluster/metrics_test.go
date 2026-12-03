package cluster

import (
	"context"
	"testing"
	"time"

	"github.com/inngest/inngest/pkg/constraintapi"
	"github.com/inngest/inngest/pkg/constraintapi/cluster/internal/metricstest"
	"github.com/stretchr/testify/require"
)

func TestRequestClassAndResult(t *testing.T) {
	class := func(c int) (string, string) {
		return opNames[c/len(levelNames)], levelNames[c%len(levelNames)]
	}
	op, level := class(requestClass(&Request{
		Op: OpAcquire,
		Acquire: &constraintapi.CapacityAcquireRequest{
			CommitLevel: constraintapi.CommitLevelTwo,
		},
	}))
	require.Equal(t, "acquire", op)
	require.Equal(t, "two", level)

	op, level = class(requestClass(&Request{Op: OpRelease}))
	require.Equal(t, "release", op)
	require.Equal(t, "none", level, "a request with no body has no commit level")

	op, level = class(requestClass(&Request{Op: OpGetCapacity}))
	require.Equal(t, "get_capacity", op)
	require.Equal(t, "none", level)

	op, _ = class(requestClass(&Request{Op: Op(200)}))
	require.Equal(t, "unknown", op)
	require.Less(t, classCount, 64, "a set of classes is one uint64")

	require.Equal(t, resultOK, responseResult(&Response{}))
	require.Equal(t, resultNotPrimary, responseResult(&Response{Err: &ResponseError{
		NotPrimary: &NotPrimaryError{},
		Retryable:  true,
	}}))
	require.Equal(t, resultUserError, responseResult(&Response{Err: &ResponseError{User: true}}))
	require.Equal(t, resultRetryable, responseResult(&Response{Err: &ResponseError{Retryable: true}}))
	require.Equal(t, resultError, responseResult(&Response{Err: &ResponseError{}}))
}

// sumGauges adds the shard gauges of every running node.
func sumGauges(c *testCluster) shardGauges {
	var sum shardGauges
	now := time.Now()
	for _, name := range c.names {
		n := c.node(name)
		if n == nil {
			continue
		}
		g := n.shardGauges(now)
		for i := range sum.roles {
			sum.roles[i] += g.roles[i]
		}
		sum.primaryNotOpen += g.primaryNotOpen
		sum.underReplicated += g.underReplicated
		sum.singleCopy += g.singleCopy
	}
	return sum
}

// TestShardGaugesCountMissingCopies kills two of three nodes.  the shards
// count as under-replicated after the first kill, and as single copies after
// the second.
func TestShardGaugesCountMissingCopies(t *testing.T) {
	const shards = 4
	c := newNodeCluster(t, 3, shards, 3)

	g := sumGauges(c)
	require.Equal(t, int64(shards), g.roles[modePrimary])
	require.Equal(t, int64(2*shards), g.roles[modeFollower])
	require.Zero(t, g.underReplicated)
	require.Zero(t, g.singleCopy)
	require.Zero(t, g.primaryNotOpen)

	c.Kill("n2")
	eventually(t, 10*time.Second, func() bool {
		g := sumGauges(c)
		return g.underReplicated == shards && g.singleCopy == 0 && g.primaryNotOpen == 0
	}, "the shards are not under-replicated after one kill, gauges %+v, table %s", sumGauges(c), tableString(c))

	c.Kill("n1")
	eventually(t, 10*time.Second, func() bool {
		g := sumGauges(c)
		return g.singleCopy == shards && g.underReplicated == shards && g.primaryNotOpen == 0
	}, "the shards are not single copies after two kills, gauges %+v, table %s", sumGauges(c), tableString(c))
}

// TestFollowerLagGauges stalls the link to the follower of a shard.  a write
// at level primary then shows as lag of the follower until the link heals.
func TestFollowerLagGauges(t *testing.T) {
	c := newNodeClusterAck(t, 2, 1, 2, 30*time.Second)
	primary := c.Table().Shards[0].Primary
	follower := followersOf(c.Table().Shards[0])[0]
	p := c.node(primary)

	c.net.Stall(primary, follower)
	acct := newTestAccount(t, c, 0, 10)
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	_, err := acct.acquire(ctx, &testRouter{c: c}, constraintapi.CommitLevelPrimary)
	require.NoError(t, err)

	eventually(t, 10*time.Second, func() bool {
		g := p.shardGauges(time.Now())
		return g.lagRecordsMax > 0 && g.lagMax > 0 && g.pending > 0 && len(g.lags) == 1
	}, "the stalled follower shows no lag, gauges %+v", p.shardGauges(time.Now()))

	c.net.Unstall(primary, follower)
	eventually(t, 10*time.Second, func() bool {
		g := p.shardGauges(time.Now())
		return g.lagRecordsMax == 0 && g.lagMax == 0
	}, "the follower still lags after the link healed, gauges %+v", p.shardGauges(time.Now()))
}

// TestReplicationDelay stalls the link to the follower of a shard for a known
// time.  the write made meanwhile is observed only after the link heals.
// its delay starts when the drain loop takes the record from the log, a few
// milliseconds after the answer, so the test asks for half the stall.
func TestReplicationDelay(t *testing.T) {
	metricstest.Reader()
	const (
		name  = "inngest_constraintstore_replication_delay"
		stall = 200 * time.Millisecond
	)
	c := newNodeClusterAck(t, 2, 1, 2, 30*time.Second)
	primary := c.Table().Shards[0].Primary
	follower := followersOf(c.Table().Shards[0])[0]
	acct := newTestAccount(t, c, 0, 10)
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()

	c.net.Stall(primary, follower)
	count, sum := metricstest.Sum(t, name, nil), metricstest.HistogramSum(t, name)
	_, err := acct.acquire(ctx, &testRouter{c: c}, constraintapi.CommitLevelPrimary)
	require.NoError(t, err)
	time.Sleep(stall)
	require.Equal(t, count, metricstest.Sum(t, name, nil), "a delay was recorded before the follower had the record")

	c.net.Unstall(primary, follower)
	eventually(t, 10*time.Second, func() bool {
		return metricstest.Sum(t, name, nil) > count
	}, "the stalled write was not observed")
	require.GreaterOrEqual(t, metricstest.HistogramSum(t, name)-sum, (stall / 2).Microseconds())
}

// TestClusterMetrics sends requests through a client, restarts a node so it
// takes the state of every shard again, and reads what the nodes sent to the
// meter provider.  every tag is one of a short list of keys and carries no
// node name.
func TestClusterMetrics(t *testing.T) {
	metricstest.Reader()
	const (
		requests  = "inngest_constraintstore_server_requests_total"
		duration  = "inngest_constraintstore_server_request_duration"
		transfers = "inngest_constraintstore_state_transfers_total"
	)
	acquired := map[string]string{
		"operation":    "acquire",
		"commit_level": "all",
		"result":       "ok",
	}
	c := newNodeCluster(t, 3, 2, 3)
	cl := newTestClient(t, c)
	beforeRequests := metricstest.Sum(t, requests, acquired)
	beforeDuration := metricstest.Sum(t, duration, map[string]string{
		"operation":    "acquire",
		"commit_level": "all",
	})
	beforeFinished := metricstest.Sum(t, transfers, map[string]string{"stage": "finished"})

	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()
	const calls = 100
	for i := range calls {
		acct := newTestAccount(t, c, i%2, 1000)
		_, err := acct.acquire(ctx, cl, constraintapi.CommitLevelAll)
		require.NoError(t, err)
	}
	require.NoError(t, c.Restart("n2"))
	c.waitStable(t)

	eventually(t, 10*time.Second, func() bool {
		return metricstest.Sum(t, requests, acquired)-beforeRequests >= calls &&
			metricstest.Sum(t, duration, map[string]string{
				"operation":    "acquire",
				"commit_level": "all",
			}) > beforeDuration &&
			metricstest.Sum(t, transfers, map[string]string{"stage": "finished"}) > beforeFinished
	}, "the request and transfer counters did not grow")
	require.Positive(t, metricstest.Sum(t, "inngest_constraintstore_state_transfer_bytes_total", nil))
	require.Positive(t, metricstest.Sum(t, "inngest_constraintstore_node_open", nil))

	points := metricstest.CheckTags(t, "inngest_constraint", []string{
		"operation",
		"commit_level",
		"result",
		"status",
		"role",
		"reason",
		"kind",
		"stage",
		// the tags of the constraint manager metrics.
		"shard",
		"attempt",
		"location",
		"service",
		"run_processing_mode",
		"limiting_constraint",
		"constraint",
	}, append([]string{"client-"}, c.names...))
	shardTagged := 0
	for _, p := range points {
		if v, ok := p.Attrs.Value("shard"); ok {
			require.Equal(t, metricShardName, v.Emit(), "metric %s", p.Name)
			shardTagged++
		}
	}
	require.Positive(t, shardTagged, "the constraint managers sent no metric")
}
