package main

import (
	"bytes"
	"context"
	"encoding/binary"
	"errors"
	"flag"
	"fmt"
	"math"
	"os"
	"slices"
	"strings"
	"time"

	"github.com/inngest/inngest/pkg/experimental/statestore/cluster"
	"github.com/inngest/inngest/pkg/experimental/statestore/cluster/tcp"
	"github.com/inngest/inngest/pkg/experimental/statestore/queue"
	"github.com/inngest/inngest/pkg/experimental/statestore/sys"
	"golang.org/x/sync/errgroup"
)

type options struct {
	perClass, workers  int
	ttl, poll, timeout time.Duration
	samples            bool
}

type lease struct {
	req                   queue.EnqueueReq
	provisional           bool
	lsn, old, fresh       uint64
	expiresMS, receivedUS int64
	polls                 int
	acked, timedOut       bool
}

func id(tag, n uint64) (v [16]byte) {
	binary.BigEndian.PutUint64(v[:], tag)
	binary.BigEndian.PutUint64(v[8:], n)
	return v
}

func stable(sh cluster.ShardRow) bool {
	return len(sh.InSync) == 3 && sh.Primary != "" && slices.Contains(sh.InSync, sh.Primary) && sh.MinCommittedTerm >= sh.Term && len(sh.Expanding) == 0
}

func prepare(t *cluster.Table, n int) (cluster.ShardRow, []lease, error) {
	var shard cluster.ShardRow
	for _, sid := range t.QueueShardIDs {
		if stable(t.Shards[sid]) {
			shard = t.Shards[sid]
			break
		}
	}
	if t.RF != 3 || shard.Primary == "" {
		return shard, nil, errors.New("no stable RF3 queue shard")
	}
	now := time.Now()
	tag := uint64(now.UnixNano())
	jobs := make([]lease, 0, 2*n)
	for seq := uint64(1); len(jobs) < cap(jobs) && seq <= 1<<24; seq++ {
		key := id(tag, seq)
		row, ok := t.RouteQueueGroup(key)
		if !ok || row.ShardID != shard.ShardID {
			continue
		}
		ptr := queue.PointerKey{Scope: queue.ScopePath{L1: key, L2: key, L3: key, L4: key}, BucketID: seq, BucketVer: 1, KeyHash: seq}
		jobs = append(jobs, lease{
			req:         queue.EnqueueReq{Pointer: ptr, ItemID: key[:], GroupID: id(uint64(now.UnixMilli())<<16|tag&0xffff, seq), AtMS: now.UnixMilli(), Payload: key[5:]},
			provisional: len(jobs)%2 == 0,
		})
	}
	if len(jobs) != cap(jobs) {
		return shard, nil, errors.New("could not route enough pointers")
	}
	return shard, jobs, nil
}

type run struct {
	options
	client *cluster.Client
	shard  cluster.ShardRow
	jobs   []lease
	slots  chan struct{}
}

func (r *run) parallel(parent context.Context, op func(context.Context, *lease) error) error {
	g, ctx := errgroup.WithContext(parent)
	g.SetLimit(r.workers)
	for i := range r.jobs {
		if ctx.Err() != nil {
			break
		}
		g.Go(func() error {
			if err := op(ctx, &r.jobs[i]); err != nil {
				return fmt.Errorf("index=%d: %w", i, err)
			}
			return nil
		})
	}
	if err := g.Wait(); err != nil {
		return err
	}
	return parent.Err()
}

func (r *run) claim(ctx context.Context, l *lease, ttl int64, retry bool) (bool, error) {
	prov := l.provisional && !retry
	owner := "original"
	if retry {
		owner = "successor"
	}
	res, err := r.client.QueueClaimBatch(ctx, queue.ClaimBatchReq{Pointer: l.req.Pointer, MaxItems: 2, LeaseTTLMS: ttl, Provisional: prov, ClientID: owner})
	received := time.Now().UnixMicro()
	if err != nil {
		return false, err
	}
	if retry && len(res.Items) == 0 {
		return false, nil
	}
	if len(res.Items) != 1 {
		return false, fmt.Errorf("expected one delivery, got %d", len(res.Items))
	}
	it := res.Items[0]
	if it.Pointer != l.req.Pointer || !bytes.Equal(it.ItemID, l.req.ItemID) || it.ItemIDHash != queue.HashItemID(l.req.ItemID) ||
		it.GroupID != l.req.GroupID || !bytes.Equal(it.Payload, l.req.Payload) || it.EnqueueLSN != l.lsn ||
		it.LeaseToken == 0 || queue.ShardIDFromLeaseToken(it.LeaseToken) != r.shard.ShardID ||
		it.Provisional != prov || queue.IsVolatileLeaseToken(it.LeaseToken) != prov || it.ClientID != owner || it.LeaseExpiresAtMS <= received/1000 {
		return false, fmt.Errorf("invalid delivery token=%d provisional=%v expires_ms=%d", it.LeaseToken, it.Provisional, it.LeaseExpiresAtMS)
	}
	var wantProv, wantConfirmed uint32
	if retry {
		if l.provisional {
			wantProv = 1
		} else {
			wantConfirmed = 1
		}
	}
	if it.ScavengeCount != wantConfirmed || it.ProvisionalExpiries != wantProv || it.LeaseToken == l.old {
		return false, fmt.Errorf("unexpected expiry counters confirmed=%d provisional=%d token=%d", it.ScavengeCount, it.ProvisionalExpiries, it.LeaseToken)
	}
	if retry {
		l.fresh, l.receivedUS = it.LeaseToken, received
	} else {
		l.old, l.expiresMS = it.LeaseToken, it.LeaseExpiresAtMS
	}
	return true, nil
}

// a waiting pointer must release its RPC slot between polls.  otherwise
// one class can keep the other from observing a successful claim.
func (r *run) recover(ctx context.Context, l *lease) error {
	delay := time.Until(time.UnixMilli(l.expiresMS))
	for {
		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-time.After(delay):
		}
		select {
		case <-ctx.Done():
			return ctx.Err()
		case r.slots <- struct{}{}:
		}
		l.polls++
		ok, err := r.claim(ctx, l, 60_000, true)
		<-r.slots
		if err != nil || ok {
			return err
		}
		delay = r.poll
	}
}

func (r *run) measure(ctx context.Context) error {
	deadline, _ := ctx.Deadline()
	pollCtx, cancel := context.WithDeadline(ctx, deadline.Add(-3*time.Second))
	defer cancel()
	g, pollCtx := errgroup.WithContext(pollCtx)
	for i := range r.jobs {
		g.Go(func() error {
			l := &r.jobs[i]
			if err := r.recover(pollCtx, l); err != nil {
				if errors.Is(pollCtx.Err(), context.DeadlineExceeded) {
					l.timedOut = true
					return nil
				}
				return fmt.Errorf("reclaim index=%d: %w", i, err)
			}
			return nil
		})
	}
	if err := g.Wait(); err != nil {
		return err
	}
	if err := r.parallel(ctx, func(ctx context.Context, l *lease) error {
		if l.timedOut {
			return nil
		}
		if err := r.client.QueueAckLease(ctx, queue.AckLeaseReq{ItemIDHash: queue.HashItemID(l.req.ItemID), LeaseToken: l.fresh, ClientID: "successor"}); err != nil {
			return err
		}
		l.acked = true
		return nil
	}); err != nil {
		return fmt.Errorf("ack: %w", err)
	}
	for i := range r.jobs {
		if !r.jobs[i].acked {
			return fmt.Errorf("recovery incomplete at index=%d", i)
		}
	}
	t, err := r.client.RefreshTable(ctx)
	if err != nil {
		return err
	}
	sh := t.Shards[r.shard.ShardID]
	if !stable(sh) || sh.Primary != r.shard.Primary || sh.Term != r.shard.Term {
		return errors.New("queue primary or term changed")
	}
	return nil
}

func (r *run) report() {
	for _, class := range []string{"provisional", "confirmed"} {
		var delays []int64
		var held, acked, timeouts, polls int
		for i, l := range r.jobs {
			if l.provisional != (class == "provisional") {
				continue
			}
			if l.old != 0 {
				held++
			}
			if l.acked {
				acked++
			}
			if l.timedOut {
				timeouts++
			}
			polls += l.polls
			if l.fresh != 0 {
				delays = append(delays, l.receivedUS-l.expiresMS*1000)
			}
			if r.samples {
				fmt.Printf("expiry_sample class=%s index=%d expires_ms=%d received_us=%d polls=%d acked=%t timeout=%t\n", class, i, l.expiresMS, l.receivedUS, l.polls, l.acked, l.timedOut)
			}
		}
		slices.Sort(delays)
		pct := func(p int) float64 {
			if len(delays) == 0 {
				return math.NaN()
			}
			return float64(delays[(len(delays)*p-1)/100]) / 1000
		}
		fmt.Printf("expiry_result class=%s shard=%d requested=%d leased=%d recovered=%d acked=%d timeouts=%d polls=%d p50_ms=%.3f p99_ms=%.3f max_ms=%.3f\n", class, r.shard.ShardID, r.perClass, held, len(delays), acked, timeouts, polls, pct(50), pct(99), pct(100))
	}
}

func (o options) execute(ctx context.Context, cl *cluster.Client) error {
	t, err := cl.RefreshTable(ctx)
	if err != nil {
		return err
	}
	sh, jobs, err := prepare(t, o.perClass)
	if err != nil {
		return err
	}
	r := run{options: o, client: cl, shard: sh, jobs: jobs, slots: make(chan struct{}, o.workers)}
	defer r.report()
	fmt.Printf("expiry_begin shard=%d primary=%s term=%d per_class=%d workers=%d ttl_ms=%d poll_ms=%d timeout_ms=%d unix_ms=%d\n", sh.ShardID, sh.Primary, sh.Term, o.perClass, o.workers, o.ttl.Milliseconds(), o.poll.Milliseconds(), o.timeout.Milliseconds(), time.Now().UnixMilli())
	if err := r.parallel(ctx, func(ctx context.Context, l *lease) error {
		resp, err := cl.QueueEnqueue(ctx, l.req)
		if err != nil {
			return err
		}
		if resp.LSN == 0 || resp.ItemIDHash != queue.HashItemID(l.req.ItemID) {
			return errors.New("invalid enqueue response")
		}
		l.lsn = resp.LSN
		return nil
	}); err != nil {
		return fmt.Errorf("enqueue: %w", err)
	}
	target := time.Now().Add(o.ttl)
	if err := r.parallel(ctx, func(ctx context.Context, l *lease) error {
		ms := time.Until(target).Milliseconds()
		if ms <= 0 {
			return errors.New("missed target expiry during setup")
		}
		_, err := r.claim(ctx, l, ms, false)
		return err
	}); err != nil {
		return fmt.Errorf("initial claim: %w", err)
	}
	earliest, latest := jobs[0].expiresMS, jobs[0].expiresMS
	for _, l := range jobs {
		earliest = min(earliest, l.expiresMS)
		latest = max(latest, l.expiresMS)
	}
	if earliest <= time.Now().UnixMilli() {
		return errors.New("first lease expired before setup completed")
	}
	fmt.Printf("expiry_held count=%d earliest_ms=%d latest_ms=%d spread_ms=%d\n", len(jobs), earliest, latest, latest-earliest)
	return r.measure(ctx)
}

func main() {
	var o options
	seeds := flag.String("seeds", "", "comma-separated RPC seed addresses")
	flag.IntVar(&o.perClass, "per-class", 1024, "leases of each class (1 to 4096)")
	flag.IntVar(&o.workers, "workers", 128, "concurrent RPC limit")
	flag.DurationVar(&o.ttl, "ttl", 3*time.Second, "time budget to establish both lease classes before a common expiry")
	flag.DurationVar(&o.poll, "poll", 25*time.Millisecond, "delay between empty claim responses and retries")
	flag.DurationVar(&o.timeout, "timeout", 40*time.Second, "hard runtime limit including setup and cleanup")
	flag.BoolVar(&o.samples, "samples", false, "print per-lease timestamps and poll counts")
	flag.Parse()
	if *seeds == "" || o.perClass < 1 || o.perClass > 4096 || o.workers < 1 || o.workers > 1024 || o.poll < time.Millisecond || o.ttl < time.Millisecond || o.timeout <= o.ttl+4*time.Second {
		fmt.Fprintln(os.Stderr, "expiry_error invalid configuration")
		os.Exit(2)
	}
	begin := time.Now()
	guard := time.AfterFunc(o.timeout, func() { fmt.Fprintln(os.Stderr, "expiry_error hard timeout"); os.Exit(1) })
	err := func() error {
		ctx, cancel := context.WithTimeout(context.Background(), o.timeout-time.Second)
		defer cancel()
		tr := tcp.New(tcp.Config{ControlStreamsPerNode: 8, BulkStreamsPerNode: 8, DialTimeout: 3 * time.Second, ReadTimeout: 5 * time.Second, WriteTimeout: 5 * time.Second})
		defer tr.Close()
		cl, err := cluster.NewClient(cluster.ClientConfig{Seeds: strings.Split(*seeds, ","), Transport: tr, Clock: sys.NewRealClock()})
		if err != nil {
			return err
		}
		defer cl.Close()
		return o.execute(ctx, cl)
	}()
	guard.Stop()
	if err != nil {
		fmt.Fprintf(os.Stderr, "expiry_error %v\n", err)
		os.Exit(1)
	}
	fmt.Printf("expiry_done elapsed_s=%.3f Errors=0 VIOL=0\n", time.Since(begin).Seconds())
}
